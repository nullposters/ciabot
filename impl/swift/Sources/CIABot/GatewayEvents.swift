import CIABotCore
import DiscordBM
import Foundation

/// The ordered gateway stream updates just the channel, role and self-member data used by delivery.
actor GatewayEvents {
    typealias Handler = @Sendable (GatewayMessage, GuildSettings, MessageEligibility) async -> Void

    private struct GuildContext {
        var owner: UserSnowflake
        var roles: [RoleSnowflake: StringBitField<Permission>]
        var botRoles: Set<RoleSnowflake>?
        var channels: [ChannelSnowflake: DiscordChannel] = [:]

        init(owner: UserSnowflake, roles: [Role]) {
            self.owner = owner
            self.roles = Dictionary(roles.map { ($0.id, $0.permissions) }, uniquingKeysWith: { _, latest in latest })
        }
    }

    /// The gateway actor owns the pending table. Replay and pipeline tasks may check a token synchronously.
    private final class PendingCreate: @unchecked Sendable {
        let original: Gateway.MessageCreate
        private let lock = NSLock()
        private var valid = true

        init(_ original: Gateway.MessageCreate) { self.original = original }
        func isCurrent() -> Bool { lock.withLock { valid } }
        func invalidate() { lock.withLock { valid = false } }

        func observe(_ update: DiscordChannel.PartialMessage) {
            // Discord also sends MESSAGE_UPDATE for automatic embed unfurls and poll results.
            // Omitted fields carry no information about whether their original value changed.
            if let edit = update.edited_timestamp, edit.date != original.edited_timestamp?.date {
                invalidate()
            } else if let content = update.content, !content.utf8.elementsEqual(original.content.utf8) {
                invalidate()
            } else if let attachments = update.attachments, attachments.map(\.id) != original.attachments.map(\.id) {
                invalidate()
            } else if let stickers = update.sticker_items, stickers.map(\.id) != (original.sticker_items ?? []).map(\.id) {
                invalidate()
            } else if let stickers = update.stickers, stickers.map(\.id) != (original.stickers ?? []).map(\.id) {
                invalidate()
            } else if update.poll != nil && original.poll == nil {
                invalidate()
            } else if let kind = update.type, kind != original.type {
                invalidate()
            } else if update.message_reference?.type == .forward || update.message_snapshots?.isEmpty == false
                        || update.flags?.contains(.hasSnapshot) == true {
                // Suppress Embeds can change after our own reply. Only a forward flag affects eligibility.
                invalidate()
            }
        }
    }

    private enum Queued: Sendable {
        case create(PendingCreate)
        case event(Gateway.Event.Payload)
    }

    private var pending: [MessageSnowflake: PendingCreate] = [:]
    private let client: any DiscordClient
    private let botID: UserSnowflake
    private let store: GuildStore
    private let commands: DiscordCommands
    private let messageHandler: Handler
    private let diagnostic: @Sendable (String) -> Void
    private var guilds: [GuildSnowflake: GuildContext] = [:]

    init(client: any DiscordClient, botID: UInt64, store: GuildStore, commands: DiscordCommands,
         diagnostic: @escaping @Sendable (String) -> Void, messageHandler: @escaping Handler) {
        self.client = client
        self.botID = UserSnowflake(String(botID))
        self.store = store
        self.commands = commands
        self.messageHandler = messageHandler
        self.diagnostic = diagnostic
    }

    /// Keep message delivery and guild/channel changes ordered. An interaction has a short
    /// response deadline and can be acknowledged while a webhook or reaction is rate-limited.
    func run<Events: AsyncSequence & Sendable>(_ events: Events) async throws where Events.Element == Gateway.Event {
        defer { discardPending() }
        let (ordered, queue) = AsyncStream<Queued>.makeStream()
        try await withThrowingTaskGroup(of: Void.self) { group in
            group.addTask {
                for await work in ordered { try await self.process(work) }
            }
            group.addTask {
                defer { queue.finish() }
                try await withThrowingDiscardingTaskGroup { interactions in
                    for try await event in events {
                        guard let payload = event.data else { continue }
                        if case .interactionCreate = payload {
                            interactions.addTask { try await self.handle(payload) }
                        } else if let work = await self.enqueue(payload) {
                            queue.yield(work)
                        }
                    }
                }
            }
            while try await group.next() != nil {}
        }
    }

    func handle(_ payload: Gateway.Event.Payload) async throws {
        if let work = enqueue(payload) { try await process(work) }
    }

    /// Invalidate at intake while delivery of an unrelated message may still be suspended.
    private func enqueue(_ payload: Gateway.Event.Payload) -> Queued? {
        switch payload {
        case .messageCreate(let raw):
            guard pending[raw.id] == nil else { return nil }
            let create = PendingCreate(raw)
            pending[raw.id] = create
            return .create(create)
        case .messageUpdate(let update):
            pending[update.id]?.observe(update)
            return nil
        case .messageDelete(let deletion):
            pending[deletion.id]?.invalidate()
            return nil
        case .messageDeleteBulk(let deletion):
            for id in deletion.ids { pending[id]?.invalidate() }
            return nil
        case .ready:
            // A new session cannot account for edits or deletes since the previous session ended.
            discardPending()
            return .event(payload)
        default:
            return .event(payload)
        }
    }

    private func discardPending() {
        for create in pending.values { create.invalidate() }
        pending.removeAll()
    }

    private func process(_ work: Queued) async throws {
        let payload: Gateway.Event.Payload
        switch work {
        case .event(let event): payload = event
        case .create(let create):
            let id = create.original.id
            defer {
                if pending[id] === create { pending.removeValue(forKey: id) }
            }
            if create.isCurrent() { await handleMessage(create) }
            return
        }
        switch payload {
        case .ready(let ready):
            guilds.removeAll()
            for guild in ready.guilds { try await observe(guild.id) }
        case .guildCreate(let guild):
            var context = GuildContext(owner: guild.owner_id, roles: guild.roles)
            context.botRoles = guild.members.first { $0.user?.id == botID }.map { Set($0.roles) }
            for channel in guild.channels + guild.threads { context.channels[channel.id] = channel }
            guilds[guild.id] = context
            try await observe(guild.id)
        case .guildUpdate(let guild):
            guilds[guild.id]?.owner = guild.owner_id
            guilds[guild.id]?.roles = GuildContext(owner: guild.owner_id, roles: guild.roles).roles
        case .guildDelete(let guild):
            guilds.removeValue(forKey: guild.id)
        case .guildRoleCreate(let change), .guildRoleUpdate(let change):
            guilds[change.guild_id]?.roles[change.role.id] = change.role.permissions
        case .guildRoleDelete(let change):
            guilds[change.guild_id]?.roles.removeValue(forKey: change.role_id)
        case .guildMemberAdd(let member), .guildMemberUpdate(let member):
            if member.user.id == botID { guilds[member.guild_id]?.botRoles = Set(member.roles) }
        case .channelCreate(let channel), .channelUpdate(let channel), .threadCreate(let channel), .threadUpdate(let channel):
            if let guild = channel.guild_id { guilds[guild]?.channels[channel.id] = channel }
        case .channelDelete(let channel):
            if let guild = channel.guild_id { guilds[guild]?.channels.removeValue(forKey: channel.id) }
        case .threadDelete(let thread):
            if let guild = thread.guild_id { guilds[guild]?.channels.removeValue(forKey: thread.id) }
        case .threadSyncList(let sync):
            let parents = sync.channel_ids.map(Set.init)
            guilds[sync.guild_id]?.channels = guilds[sync.guild_id]?.channels.filter { _, channel in
                guard channel.isThread, let parent = channel.parent_id else { return true }
                return parents.map { !$0.contains(ChannelSnowflake(parent)) } ?? false
            } ?? [:]
            for thread in sync.threads { guilds[sync.guild_id]?.channels[thread.id] = thread }
        case .interactionCreate(let interaction):
            await commands.handle(interaction)
        default:
            break
        }
    }

    private func observe(_ guild: GuildSnowflake) async throws {
        guard let id = UInt64(guild.rawValue) else { return }
        try await store.observe(id)
        await commands.observeGuild(id)
    }

    private func handleMessage(_ create: PendingCreate) async {
        let raw = create.original
        guard let guild = raw.guild_id, let guildID = UInt64(guild.rawValue),
              let channelID = UInt64(raw.channel_id.rawValue), let messageID = UInt64(raw.id.rawValue),
              let author = raw.author, let authorID = UInt64(author.id.rawValue), author.bot != true,
              raw.webhook_id == nil, raw.type == .default || raw.type == .reply,
              raw.message_reference?.type != .forward, raw.flags?.contains(.hasSnapshot) != true,
              raw.message_snapshots?.isEmpty != false else { return }
        do {
            let settings = try await store.settings(for: guildID)
            // A bypass must not cause any Discord requests, even on a cold channel cache.
            guard create.isCurrent(), !MessageEligibility.bypasses(raw.content, prefix: settings.bypassPrefix) else { return }
            let context = await channelContext(for: raw, guild: guild)
            guard create.isCurrent() else { return }
            let defaultIndex = author.discriminator == "0" ? (authorID >> 22) % 6 : (UInt64(author.discriminator) ?? 0) % 5
            let message = GatewayMessage(
                guildID: guildID, channelID: channelID, messageID: messageID, authorID: authorID, content: raw.content,
                timestamp: raw.timestamp.date, flags: UInt64(raw.flags?.rawValue ?? 0), parentID: context.parent,
                permissions: context.permissions, canReplace: context.canReplace && raw.attachments.isEmpty
                    && raw.sticker_items?.isEmpty != false && raw.stickers?.isEmpty != false && raw.poll == nil,
                reply: Self.reply(to: raw, guild: guild), username: author.username, nickname: raw.member?.nick,
                displayName: author.global_name,
                serverAvatarURL: raw.member?.avatar.map {
                    CDNEndpoint.guildMemberAvatar(guildId: guild, userId: author.id, avatar: Self.imageFile($0)).url
                },
                userAvatarURL: author.avatar.map { CDNEndpoint.userAvatar(userId: author.id, avatar: Self.imageFile($0)).url },
                defaultAvatarURL: CDNEndpoint.defaultUserAvatar(discriminator: String(defaultIndex)).url,
                isCurrent: { create.isCurrent() }
            )
            if let eligibility = MessageEligibility.evaluate(message, settings: settings, now: Date()) {
                await messageHandler(message, settings, eligibility)
            }
        } catch {
            diagnostic("Read message settings failed for guild \(guildID).")
        }
    }

    private static func imageFile(_ hash: String) -> String {
        hash + (hash.hasPrefix("a_") ? ".gif" : ".png")
    }

    private static func reply(to raw: Gateway.MessageCreate, guild: GuildSnowflake) -> ReplayText.Reply? {
        guard raw.type == .reply, let reference = raw.message_reference, let messageID = reference.message_id else { return nil }
        let referenced = raw.referenced_message?.value
        let author: ReplayText.Reply.Author
        if referenced?.webhook_id != nil {
            author = .webhook
        } else if let id = referenced?.author?.id {
            author = .user(id: id.rawValue)
        } else {
            author = .unknown
        }
        return .init(guildID: (reference.guild_id ?? guild).rawValue, channelID: (reference.channel_id ?? raw.channel_id).rawValue,
                     messageID: messageID.rawValue, author: author)
    }

    private func channelContext(for raw: Gateway.MessageCreate, guild: GuildSnowflake) async
        -> (parent: UInt64?, canReplace: Bool, permissions: MessagePermissions) {
        var parent: UInt64?
        do {
            if guilds[guild] == nil {
                let details = try await client.getGuild(id: guild).decode()
                guilds[guild] = GuildContext(owner: details.owner_id, roles: details.roles)
            }
            let channel = try await channel(raw.channel_id, guild: guild)
            var permissionChannel = channel
            if channel.isThread {
                guard let id = channel.parent_id, let parentID = UInt64(id.rawValue) else { throw ContextError.unknownChannel }
                parent = parentID
                permissionChannel = try await self.channel(ChannelSnowflake(id), guild: guild)
            }
            // DiscordBM 1.16.2 represents guild media channels (wire type 16) as undocumented.
            let isOpeningPost = channel.isThread && raw.id.rawValue == channel.id.rawValue
                && (permissionChannel.type == .guildForum || permissionChannel.type?.rawValue == 16)
            if guilds[guild]?.botRoles == nil {
                let member = try await client.getGuildMember(guildId: guild, userId: botID).decode()
                guilds[guild]?.botRoles = Set(member.roles)
            }
            guard let context = guilds[guild], let botRoles = context.botRoles else { throw ContextError.unknownGuild }
            let permissions = Self.permissions(
                guild: guild, owner: context.owner, bot: botID, botRoles: botRoles,
                roles: context.roles, overwrites: permissionChannel.permission_overwrites ?? []
            )
            return (parent, !isOpeningPost, permissions)
        } catch {
            diagnostic("Read channel permissions failed for guild \(guild.rawValue), channel \(raw.channel_id.rawValue).")
            return (parent, false, MessagePermissions())
        }
    }

    private enum ContextError: Error { case unknownGuild, unknownChannel }

    private func channel(_ id: ChannelSnowflake, guild: GuildSnowflake) async throws -> DiscordChannel {
        if let cached = guilds[guild]?.channels[id], cached.type != nil { return cached }
        let channel = try await client.getChannel(id: id).decode()
        guard channel.id == id, channel.type != nil, channel.guild_id == guild else { throw ContextError.unknownChannel }
        guilds[guild]?.channels[id] = channel
        return channel
    }

    /// Discord applies @everyone, the union of member-role overwrites, then the member overwrite.
    static func permissions(
        guild: GuildSnowflake, owner: UserSnowflake, bot: UserSnowflake, botRoles: Set<RoleSnowflake>,
        roles: [RoleSnowflake: StringBitField<Permission>], overwrites: [DiscordChannel.Overwrite]
    ) -> MessagePermissions {
        let everyone = RoleSnowflake(guild)
        var bits = roles[everyone] ?? []
        for role in botRoles { bits.formUnion(roles[role] ?? []) }
        let administrator = owner == bot || bits.contains(.administrator)
        if !administrator {
            var roleAllow: StringBitField<Permission> = []
            var roleDeny: StringBitField<Permission> = []
            var individual: DiscordChannel.Overwrite?
            for overwrite in overwrites {
                switch overwrite.type {
                case .role where overwrite.id == everyone:
                    bits.subtract(overwrite.deny)
                    bits.formUnion(overwrite.allow)
                case .role where botRoles.contains(RoleSnowflake(overwrite.id)):
                    roleAllow.formUnion(overwrite.allow)
                    roleDeny.formUnion(overwrite.deny)
                case .member where overwrite.id == bot:
                    individual = overwrite
                default:
                    break
                }
            }
            bits.subtract(roleDeny)
            bits.formUnion(roleAllow)
            if let individual {
                bits.subtract(individual.deny)
                bits.formUnion(individual.allow)
            }
        }
        guard administrator || bits.contains(.viewChannel) else { return .init() }
        func has(_ permission: Permission) -> Bool { administrator || bits.contains(permission) }
        return .init(viewChannel: true, manageMessages: has(.manageMessages), manageWebhooks: has(.manageWebhooks),
                     sendMessages: has(.sendMessages), sendMessagesInThreads: has(.sendMessagesInThreads),
                     embedLinks: has(.embedLinks), addReactions: has(.addReactions))
    }
}

private extension DiscordChannel {
    var isThread: Bool { type == .publicThread || type == .privateThread || type == .announcementThread }
}

extension DiscordMessageEffects: MessageEffects {}

extension GatewayEvents {
    static func makePipeline(
        client: any DiscordClient, replayWrites: any DiscordClient, store: GuildStore, botUserID: UInt64,
        diagnostic: @escaping @Sendable (String) -> Void
    ) -> MessagePipeline {
        let replays = DiscordReplay(client: client, botUserID: botUserID, writeClient: replayWrites, log: diagnostic)
        return MessagePipeline(store: store, effects: DiscordMessageEffects(client: client, diagnostic: diagnostic), replay: { message, body in
            let author = ReplayAuthor(username: message.username, nickname: message.nickname, displayName: message.displayName,
                                      serverAvatarURL: message.serverAvatarURL, userAvatarURL: message.userAvatarURL,
                                      defaultAvatarURL: message.defaultAvatarURL)
            let source = ReplaySource(channelID: message.channelID, parentChannelID: message.parentID, messageID: message.messageID,
                                      manageMessages: message.permissions.manageMessages, manageWebhooks: message.permissions.manageWebhooks,
                                      author: author, isCurrent: message.isCurrent)
            return await replays.deliver(source, body: body)
        }, diagnostic: diagnostic)
    }
}
