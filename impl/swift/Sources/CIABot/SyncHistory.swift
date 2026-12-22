import CIABotCore
import DiscordBM
import Foundation

/// All live notifications wake this same history reader. A gateway frame or POST receipt
/// alone cannot prove that Discord has delivered the preceding channel messages.
struct SyncHistory: Sendable {
    typealias Download = @Sendable (_ address: String, _ maxBytes: Int) async throws -> Data

    let client: any DiscordClient
    let store: GuildStore
    let settings: SyncStateSettings
    let guild: UInt64
    let bot: UInt64
    let download: Download
    let now: @Sendable () -> Date
    let diagnostic: @Sendable (String) -> Void

    private var channel: ChannelSnowflake { ChannelSnowflake(settings.channel) }

    func start() async throws {
        try await store.observe(guild)
        var head = try await store.syncCursor(guild: guild, channel: settings.channel)
        if head == nil {
            let page = try await client.listMessages(channelId: channel, limit: 1).decode()
            head = try page.first.map { try identifier($0) } ?? 0
        }
        _ = try await store.startSync(guild: guild, channel: settings.channel, startingAfter: head ?? 0, now: now)
    }

    private func identifier(_ message: DiscordChannel.Message) throws -> UInt64 {
        guard message.channel_id == channel, let id = UInt64(message.id.rawValue), id > 0 else {
            throw TransferError("Invalid message in sync channel history.")
        }
        return id
    }

    /// Discord's 'after' query selects the next page, returned newest-first.
    /// Persist each item before moving on, so a failed fetch cannot strand a gap.
    func read() async throws -> UInt64 {
        guard var cursor = try await store.syncCursor(guild: guild, channel: settings.channel) else {
            throw TransferError("Sync history has not been initialized.")
        }
        while true {
            try Task.checkCancellation()
            let page = try await client.listMessages(channelId: channel, after: MessageSnowflake(cursor), limit: 100).decode()
            let ordered = try page.map { (try identifier($0), $0) }.sorted { $0.0 < $1.0 }
            let previous = cursor
            for (id, message) in ordered where id > cursor {
                try Task.checkCancellation()
                try await apply(message, id: id)
                cursor = id
            }
            if page.count < 100 { return cursor }
            guard cursor > previous else { throw TransferError("Sync history returned a stale page.") }
        }
    }

    private func apply(_ message: DiscordChannel.Message, id: UInt64) async throws {
        guard let identity = message.author, let author = UInt64(identity.id.rawValue),
              SyncEnvelope.accepts(author: author, bot: bot, peers: settings.peers, isBot: identity.bot == true,
                                   webhook: message.webhook_id != nil),
              SyncEnvelope.matches(channel: UInt64(message.channel_id.rawValue) ?? 0, configuredChannel: settings.channel,
                                   filenames: message.attachments.map(\.filename)),
              let attachment = message.attachments.first, (0...ActivityDataFile.maxBytes).contains(attachment.size),
              let envelope = try await decode(attachment.url) else {
            try await store.advanceSyncCursor(guild: guild, channel: settings.channel, message: id)
            return
        }
        let inventory: SyncInventory
        if let channels = envelope.requestedChannels {
            inventory = try await SettingsTransfer.syncInventory(client: client, guild: guild, requestedChannels: channels)
        } else { inventory = SyncInventory(nil) }
        let invalid = try await store.applySync(envelope, guild: guild, channel: settings.channel, message: id,
                                                now: now(), inventory: inventory, isSelf: author == bot)
        for index in invalid { diagnostic("Sync skipped invalid event \(index) in message \(id).") }
    }

    private func decode(_ url: String) async throws -> SyncEnvelope? {
        do {
            let data = try await download(url, ActivityDataFile.maxBytes)
            return SyncEnvelope.decode(data, guild: guild)
        } catch is AttachmentDownload.Invalid {
            return nil
        }
    }
}
