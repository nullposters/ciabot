import CIABotCore
import DiscordBM
import Foundation

/// All live notifications wake this same history reader. A gateway frame or POST receipt
/// alone cannot prove that Discord has delivered the preceding channel messages.
struct SyncHistory: Sendable {
    typealias Download = @Sendable (_ address: String, _ maxBytes: Int) async throws -> Data
    typealias SelfPost = @Sendable (_ id: UInt64, _ nonce: String) async -> Void

    // History only needs cursor and sync metadata. Discord message snapshots and
    // components can have shapes the full message model cannot decode.
    private struct HistoryMessage: Decodable {
        struct Author: Decodable {
            let id: UserSnowflake
            let bot: Bool?
        }

        struct Attachment: Decodable {
            let filename: String
            let size: Int
            let url: String
        }

        let id: MessageSnowflake
        let channel_id: ChannelSnowflake
        let author: Author?
        let webhook_id: WebhookSnowflake?
        let content: String
        let attachments: [Attachment]
    }

    private struct Post {
        let address: String
        let isSelf: Bool
        let nonce: String?
    }
    private typealias Entry = (id: UInt64, post: Post?)

    let client: any DiscordClient
    let store: GuildStore
    let settings: SyncStateSettings
    let guild: UInt64
    let bot: UInt64
    let download: Download
    let now: @Sendable () -> Date
    let diagnostic: @Sendable (String) -> Void

    private var channel: ChannelSnowflake { ChannelSnowflake(settings.channel) }

    func start(before firstBoundary: UInt64? = nil, onCapture: @Sendable () async throws -> Void = {},
               onNewBaseline: @Sendable () async throws -> Void = {}) async throws {
        await store.beginSyncCapture(guild: guild, channel: settings.channel, now: now)
        try await onCapture()
        try await store.observe(guild)
        var head = try await store.syncCursor(guild: guild, channel: settings.channel)
        if head == nil {
            // A first install skips posts from before the original lookup.
            try await onNewBaseline()
            let response = try await client.listMessages(channelId: channel,
                                                         before: firstBoundary.map { MessageSnowflake($0) }, limit: 1)
            let page = try response.httpResponse.decode(as: [HistoryMessage].self)
            head = try page.first.map { try identifier($0) } ?? 0
        }
        _ = try await store.startSync(guild: guild, channel: settings.channel, startingAfter: head ?? 0, now: now)
    }

    private func identifier(_ message: HistoryMessage) throws -> UInt64 {
        guard message.channel_id == channel, let id = UInt64(message.id.rawValue), id > 0 else {
            throw TransferError("Invalid message in sync channel history.")
        }
        return id
    }

    /// Persist each item before moving on, so a failed fetch cannot strand a gap.
    func read(requiring snapshot: UInt64? = nil, onSelfPost: SelfPost = { _, _ in }) async throws -> UInt64 {
        guard var cursor = try await store.syncCursor(guild: guild, channel: settings.channel) else {
            throw TransferError("Sync history has not been initialized.")
        }
        var confirmed = snapshot == nil
        while true {
            let (entries, next) = try await page(after: cursor)
            // An accepted upload can be recognized even when an earlier attachment on the page cannot be fetched.
            for (id, post) in entries where id > cursor {
                try Task.checkCancellation()
                if let nonce = post?.nonce { await onSelfPost(id, nonce) }
            }
            for (id, post) in entries where id > cursor {
                try Task.checkCancellation()
                try await apply(post, id: id, requireAttachment: id == snapshot)
                if id == snapshot { confirmed = true }
                cursor = id
            }
            if next == nil {
                guard confirmed else { throw TransferError("Could not verify the sync snapshot in channel history.") }
                return cursor
            }
        }
    }

    /// Reconcile an uncertain upload without downloading attachments or advancing the persisted cursor.
    /// Report each full page without a match so interrupted lookups can resume.
    func findPost(nonce: String, after: UInt64, onScannedPage: @Sendable (UInt64) async -> Void) async throws -> UInt64? {
        var cursor = after
        while true {
            let (entries, next) = try await page(after: cursor)
            if let match = entries.first(where: { $0.id > cursor && $0.post?.nonce == nonce }) { return match.id }
            guard let next else { return nil }
            await onScannedPage(next)
            cursor = next
        }
    }

    func confirmsDeletion(of id: UInt64) async throws -> Bool {
        try Task.checkCancellation()
        let response = try await client.getMessage(channelId: channel, messageId: MessageSnowflake(id))
        guard response.httpResponse.status.code == 404, case let .jsonError(detail)? = response.asError() else { return false }
        return detail.code == .unknownMessage
    }

    /// Discord's 'after' query selects the next page, returned newest-first.
    private func page(after cursor: UInt64) async throws -> (entries: [Entry], next: UInt64?) {
        let limit = 100
        try Task.checkCancellation()
        let response = try await client.listMessages(channelId: channel, after: MessageSnowflake(cursor), limit: limit)
        let messages = try response.httpResponse.decode(as: [HistoryMessage].self)
        let entries: [Entry] = try messages.map { (try identifier($0), trustedPost($0)) }.sorted { $0.0 < $1.0 }
        guard messages.count >= limit else { return (entries, nil) }
        guard let next = entries.last?.id, next > cursor else { throw TransferError("Sync history returned a stale page.") }
        return (entries, next)
    }

    private func trustedPost(_ message: HistoryMessage) -> Post? {
        guard let identity = message.author, let author = UInt64(identity.id.rawValue),
              SyncEnvelope.accepts(author: author, bot: bot, peers: settings.peers, isBot: identity.bot == true,
                                   webhook: message.webhook_id != nil),
              SyncEnvelope.matches(channel: UInt64(message.channel_id.rawValue) ?? 0, configuredChannel: settings.channel,
                                   filenames: message.attachments.map(\.filename)),
              let attachment = message.attachments.first, (0...ActivityDataFile.maxBytes).contains(attachment.size) else { return nil }
        let isSelf = author == bot
        return Post(address: attachment.url, isSelf: isSelf, nonce: isSelf ? SyncUpload.nonce(in: message.content) : nil)
    }

    private func apply(_ post: Post?, id: UInt64, requireAttachment: Bool) async throws {
        guard let post else {
            try await store.advanceSyncCursor(guild: guild, channel: settings.channel, message: id)
            if requireAttachment { throw TransferError("The sync snapshot attachment is no longer available.") }
            return
        }
        let envelope: SyncEnvelope?
        do {
            envelope = try await decode(post.address)
        } catch AttachmentDownload.Missing.gone {
            try await store.advanceSyncCursor(guild: guild, channel: settings.channel, message: id)
            diagnostic("Sync skipped missing attachment in message \(id).")
            if requireAttachment { throw TransferError("The sync snapshot attachment is no longer available.") }
            return
        }
        guard let envelope else {
            try await store.advanceSyncCursor(guild: guild, channel: settings.channel, message: id)
            if requireAttachment { throw TransferError("Could not decode the sync snapshot.") }
            return
        }
        let inventory: SyncInventory
        if let channels = envelope.requestedChannels {
            inventory = try await SettingsTransfer.syncInventory(client: client, guild: guild, requestedChannels: channels)
        } else { inventory = SyncInventory(nil) }
        let invalid = try await store.applySync(envelope, guild: guild, channel: settings.channel, message: id,
                                                now: now(), inventory: inventory, isSelf: post.isSelf)
        for index in invalid { diagnostic("Sync skipped invalid event \(index) in message \(id).") }
        if requireAttachment && !invalid.isEmpty { throw TransferError("Could not apply the sync snapshot.") }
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
