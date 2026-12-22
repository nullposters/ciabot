import CIABotCore
import DiscordBM
import Foundation

actor DiscordSyncRoles {
    let client: any DiscordClient
    let settings: SyncRoleSettings
    let bot: UInt64
    let diagnostic: @Sendable (String) -> Void
    private var announcement: (id: UInt64, sent: Date)?

    init(client: any DiscordClient, settings: SyncRoleSettings, bot: UInt64,
         diagnostic: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.settings = settings
        self.bot = bot
        self.diagnostic = diagnostic
    }

    private var channel: ChannelSnowflake { .init(String(settings.channel)) }

    func run(validatedGuild: UInt64? = nil) async {
        let body: Data
        do {
            if let validatedGuild {
                guard validatedGuild == settings.guild else { throw SyncChannel.Failure.wrongGuild }
            } else {
                _ = try await SyncChannel.validate(client: client, channel: settings.channel, bot: bot, expectedGuild: settings.guild)
            }
            body = try SyncRoleProtocol.encode(guild: settings.guild, channel: settings.channel, roles: settings.roles)
        } catch {
            diagnostic("Sync roles: \(error as? SyncChannel.Failure ?? .unavailable)")
            return
        }

        var registry = SyncRoleRegistry()
        // A permission recheck restarts polling without renewing an existing claim early.
        if let announcement {
            registry.observe(author: bot, message: announcement.id, roles: settings.roles)
        }
        var cursor: UInt64 = 0
        var previous: [SyncRole: UInt64]?
        while !Task.isCancelled {
            let now = Date()
            if now.timeIntervalSince(announcement?.sent ?? .distantPast) >= SyncRoleProtocol.refresh {
                do {
                    let message = try await announce(body)
                    registry.observe(author: bot, message: message, roles: settings.roles)
                    announcement = (message, now)
                    diagnostic("Sync roles: announced \(settings.roles.map(\.rawValue).joined(separator: ", ")).")
                } catch {
                    if !Task.isCancelled { diagnostic("Sync roles: could not announce.") }
                }
            }
            do {
                cursor = try await read(now: now, cursor: cursor, registry: &registry)
            } catch {
                if !Task.isCancelled { diagnostic("Sync roles: could not read announcements.") }
            }
            let owners = registry.owners(at: Date())
            if owners != previous {
                let video = owners[.video].map(String.init) ?? "unclaimed"
                let dossiers = owners[.dossiers].map(String.init) ?? "unclaimed"
                diagnostic("Sync roles: resolved video=\(video) dossiers=\(dossiers).")
                previous = owners
            }
            do { try await Task.sleep(for: SyncRoleProtocol.poll) } catch { return }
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

    // The cursor is specific to the role protocol. Initial polling includes any unexpired claims.
    private func read(now: Date, cursor: UInt64, registry: inout SyncRoleRegistry) async throws -> UInt64 {
        let floor = max(cursor, SyncRoleProtocol.firstID(at: now - SyncRoleProtocol.lease))
        var before: UInt64?
        var newest = cursor
        let pageLimit = 100
        while !Task.isCancelled {
            let page = try await client.listMessages(
                channelId: channel, before: before.map { MessageSnowflake(String($0)) }, limit: pageLimit
            ).decode()
            var oldest: UInt64?
            for message in page {
                guard let id = UInt64(message.id.rawValue) else { continue }
                oldest = min(oldest ?? id, id)
                guard id > floor, before.map({ id < $0 }) ?? true else { continue }
                newest = max(newest, id)
                try await read(message, id: id, registry: &registry)
            }
            guard page.count == pageLimit, let oldest, oldest > floor, oldest != before else { return newest }
            before = oldest
        }
        return newest
    }

    private func read(_ message: DiscordChannel.Message, id: UInt64, registry: inout SyncRoleRegistry) async throws {
        guard message.channel_id == channel, message.author?.bot == true, message.webhook_id == nil,
              let identity = message.author?.id, let author = UInt64(identity.rawValue),
              author == bot || settings.peers.contains(author), message.attachments.count == 1,
              let attachment = message.attachments.first, attachment.filename == SyncRoleProtocol.filename,
              (0...SyncRoleProtocol.maxBytes).contains(attachment.size) else { return }
        let data: Data
        do { data = try await AttachmentDownload.read(attachment.url, maxBytes: SyncRoleProtocol.maxBytes) }
        catch is AttachmentDownload.Invalid { return }
        if let roles = SyncRoleProtocol.decode(data, guild: settings.guild, channel: settings.channel) {
            registry.observe(author: author, message: id, roles: roles)
        }
    }
}
