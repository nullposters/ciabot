import CIABotCore
import DiscordBM
import Foundation

struct DiscordSyncRoles: Sendable {
    let client: any DiscordClient
    let settings: SyncRoleSettings
    let bot: UInt64
    let diagnostic: @Sendable (String) -> Void

    private var channel: ChannelSnowflake { .init(String(settings.channel)) }
    private var guild: GuildSnowflake { .init(String(settings.guild)) }

    func run() async {
        let body: Data
        do {
            try await checkChannel()
            body = try SyncRoleProtocol.encode(guild: settings.guild, channel: settings.channel, roles: settings.roles)
        } catch {
            diagnostic("Sync roles: could not validate the configured private channel in server \(settings.guild).")
            return
        }

        var registry = SyncRoleRegistry()
        var sent = Date.distantPast
        var cursor: UInt64 = 0
        var previous: [SyncRole: UInt64]?
        while !Task.isCancelled {
            let now = Date()
            if now.timeIntervalSince(sent) >= SyncRoleProtocol.refresh {
                do {
                    let message = try await announce(body)
                    registry.observe(author: bot, message: message, roles: settings.roles)
                    sent = now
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

    private enum ScopeError: Error { case invalidChannel, publicChannel, missingPermissions, invalidReceipt }

    private func checkChannel() async throws {
        let target = try await client.getChannel(id: channel).decode()
        guard target.id == channel, target.guild_id == guild, target.type == .guildText else {
            throw ScopeError.invalidChannel
        }
        let details = try await client.getGuild(id: guild).decode()
        let permissionRoles = Dictionary(uniqueKeysWithValues: details.roles.map { ($0.id, $0.permissions) })
        let everyoneID = RoleSnowflake(guild)
        let overwrites = target.permission_overwrites ?? []
        guard var everyone = permissionRoles[everyoneID] else { throw ScopeError.missingPermissions }
        if everyone.contains(.administrator) { throw ScopeError.publicChannel }
        if let overwrite = overwrites.first(where: { $0.type == .role && $0.id == everyoneID }) {
            everyone.subtract(overwrite.deny)
            everyone.formUnion(overwrite.allow)
        }
        guard !everyone.contains(.viewChannel) else { throw ScopeError.publicChannel }

        let selfID = UserSnowflake(String(bot))
        let member = try await client.getGuildMember(guildId: guild, userId: selfID).decode()
        let (bits, administrator) = GatewayEvents.permissionBits(
            guild: guild, owner: details.owner_id, bot: selfID, botRoles: Set(member.roles),
            roles: permissionRoles, overwrites: overwrites
        )
        let required: [Permission] = [.viewChannel, .sendMessages, .attachFiles, .readMessageHistory]
        guard administrator || required.allSatisfy({ bits.contains($0) }) else {
            throw ScopeError.missingPermissions
        }
    }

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
              attachment.size <= SyncRoleProtocol.maxBytes else { return }
        let data = try await AttachmentDownload.read(attachment.url)
        if let roles = SyncRoleProtocol.decode(data, guild: settings.guild, channel: settings.channel) {
            registry.observe(author: author, message: id, roles: roles)
        }
    }
}
