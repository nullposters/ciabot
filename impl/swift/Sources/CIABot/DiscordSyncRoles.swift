import CIABotCore
import DiscordBM
import Foundation

actor DiscordSyncRoles {
    let client: any DiscordClient
    let settings: SyncRoleSettings
    let bot: UInt64
    let diagnostic: @Sendable (String) -> Void
    private let download: SyncHistory.Download
    private let now: @Sendable () -> Date
    private let sleep: @Sendable () async throws -> Void

    // The observer is tied to one guild and channel for its lifetime.
    private var registry = SyncRoleRegistry()
    private var cursor: UInt64 = 0
    private var previousOwners: [SyncRole: UInt64]?
    private var lastAnnouncement: Date?
    private var running = false

    init(client: any DiscordClient, settings: SyncRoleSettings, bot: UInt64,
         download: @escaping SyncHistory.Download = AttachmentDownload.read(_:maxBytes:),
         now: @escaping @Sendable () -> Date = Date.init,
         sleep: @escaping @Sendable () async throws -> Void = { try await Task.sleep(for: SyncRoleProtocol.poll) },
         diagnostic: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.settings = settings
        self.bot = bot
        self.download = download
        self.now = now
        self.sleep = sleep
        self.diagnostic = diagnostic
    }

    private var channel: ChannelSnowflake { .init(String(settings.channel)) }

    func run(validatedGuild: UInt64? = nil) async {
        guard !running, !Task.isCancelled else { return }
        running = true
        defer { running = false }
        let body: Data
        do {
            if let validatedGuild {
                guard validatedGuild == settings.guild else { throw SyncChannel.Failure.wrongGuild }
            } else {
                _ = try await SyncChannel.validate(client: client, channel: settings.channel, bot: bot, expectedGuild: settings.guild)
            }
            body = try SyncRoleProtocol.encode(guild: settings.guild, channel: settings.channel, roles: settings.roles)
        } catch {
            if !Task.isCancelled { diagnostic("Sync roles: \(error as? SyncChannel.Failure ?? .unavailable)") }
            return
        }

        while !Task.isCancelled {
            let polledAt = now()
            if polledAt.timeIntervalSince(lastAnnouncement ?? .distantPast) >= SyncRoleProtocol.refresh {
                do {
                    let message = try await announce(body)
                    registry.observe(author: bot, message: message, roles: settings.roles)
                    lastAnnouncement = polledAt
                    guard !Task.isCancelled else { return }
                    diagnostic("Sync roles: announced \(settings.roles.map(\.rawValue).joined(separator: ", ")).")
                } catch {
                    guard !Task.isCancelled else { return }
                    diagnostic("Sync roles: could not announce.")
                }
            }
            do {
                cursor = try await read(now: polledAt, cursor: cursor)
            } catch {
                guard !Task.isCancelled else { return }
                diagnostic("Sync roles: could not read announcements.")
            }
            guard !Task.isCancelled else { return }
            let owners = registry.owners(at: now())
            if owners != previousOwners {
                let video = owners[.video].map(String.init) ?? "unclaimed"
                let dossiers = owners[.dossiers].map(String.init) ?? "unclaimed"
                diagnostic("Sync roles: resolved video=\(video) dossiers=\(dossiers).")
                previousOwners = owners
            }
            do { try await sleep() } catch { return }
        }
    }

    private enum ScopeError: Error { case invalidReceipt }

    private func announce(_ body: Data) async throws -> UInt64 {
        let file = RawFile(data: .init(bytes: body), filename: SyncRoleProtocol.filename)
        let payload = Payloads.CreateMessage(
            content: "CIABot role announcement", allowed_mentions: .init(parse: [], replied_user: false), files: [file],
            attachments: [.init(index: 0, filename: SyncRoleProtocol.filename)]
        )
        let sent = try await client.createMessage(channelId: channel, payload: payload).decode()
        guard let id = UInt64(sent.id.rawValue) else { throw ScopeError.invalidReceipt }
        return id
    }

    // Advance the cursor only after reading all pages. Valid claims already read keep their original message IDs.
    private func read(now: Date, cursor: UInt64) async throws -> UInt64 {
        let floor = max(cursor, SyncRoleProtocol.firstID(at: now - SyncRoleProtocol.lease))
        var before: UInt64?
        var newest = cursor
        let pageLimit = 100
        while true {
            try Task.checkCancellation()
            let page = try await client.listMessages(
                channelId: channel, before: before.map { MessageSnowflake(String($0)) }, limit: pageLimit
            ).decode()
            try Task.checkCancellation()
            var oldest: UInt64?
            for message in page {
                guard let id = UInt64(message.id.rawValue) else { continue }
                oldest = min(oldest ?? id, id)
                guard id > floor, before.map({ id < $0 }) ?? true else { continue }
                try await read(message, id: id)
                newest = max(newest, id)
            }
            guard page.count == pageLimit, let oldest, oldest > floor, oldest != before else { return newest }
            before = oldest
        }
    }

    private func read(_ message: DiscordChannel.Message, id: UInt64) async throws {
        guard message.channel_id == channel, message.author?.bot == true, message.webhook_id == nil,
              let identity = message.author?.id, let author = UInt64(identity.rawValue),
              author == bot || settings.peers.contains(author), message.attachments.count == 1,
              let attachment = message.attachments.first, attachment.filename == SyncRoleProtocol.filename,
              (0...SyncRoleProtocol.maxBytes).contains(attachment.size) else { return }
        try Task.checkCancellation()
        let data: Data
        do { data = try await download(attachment.url, SyncRoleProtocol.maxBytes) }
        catch is AttachmentDownload.Invalid { return }
        try Task.checkCancellation()
        if let roles = SyncRoleProtocol.decode(data, guild: settings.guild, channel: settings.channel) {
            registry.observe(author: author, message: id, roles: roles)
        }
    }
}
