import CIABotCore
import DiscordBM
import Foundation

/// The ordered gateway stream updates just the channel, role and self-member data used by delivery.
actor GatewayEvents {
    typealias Handler = @Sendable (GatewayMessage, GuildSettings, MessageEligibility) async -> Void
    typealias PresenceRequest = @Sendable (Gateway.RequestGuildMembers) async -> Void

    private struct GuildContext {
        var owner: UserSnowflake
        var roles: [RoleSnowflake: StringBitField<Permission>]
        var botRoles: Set<RoleSnowflake>?
        var boostTier = 0
        var channels: [ChannelSnowflake: DiscordChannel] = [:]

        init(owner: UserSnowflake, roles: [Role]) {
            self.owner = owner
            self.roles = Dictionary(roles.map { ($0.id, $0.permissions) }, uniquingKeysWith: { _, latest in latest })
        }
    }

    /// The gateway actor owns the pending table. Replay and pipeline tasks may check a token synchronously.
    private final class PendingCreate: @unchecked Sendable {
        let original: Gateway.MessageCreate
        let authorRoles: Set<UInt64>?
        let election: PendingElection?
        let waitsInElectionQueue: Bool
        private let lock = NSLock()
        private var valid = true
        // A delete can arrive before the POST response identifies the replay. On a burst of
        // unrelated deletes, retain the original instead of evicting a potentially relevant ID.
        private var unusableReplays: Set<UInt64>? = []
        private var watchedReplay: (id: UInt64, body: String, author: ReplayAuthor)?
        private var video: VideoDelivery.Job?

        init(_ original: Gateway.MessageCreate, election: PendingElection?, waitsInElectionQueue: Bool) {
            self.original = original
            self.election = election
            self.waitsInElectionQueue = waitsInElectionQueue
            authorRoles = original.member?.roles.flatMap { roles in
                let ids = roles.compactMap { UInt64($0.rawValue) }
                return ids.count == roles.count ? Set(ids) : nil
            }
        }
        func isCurrent() -> Bool { lock.withLock { valid } }
        func invalidate() { lock.withLock { valid = false } }
        func scheduleVideo(_ job: @escaping VideoDelivery.Job) { lock.withLock { video = job } }
        func takeVideo() -> VideoDelivery.Job? {
            lock.withLock {
                defer { video = nil }
                return video
            }
        }
        func loseSession() {
            lock.withLock {
                valid = false
                unusableReplays = nil
            }
        }

        func observeDeletion(_ id: UInt64) {
            lock.withLock {
                unusableReplays?.insert(id)
                if let count = unusableReplays?.count, count > 128 { unusableReplays = nil }
            }
        }

        func replayIsPresent(_ id: UInt64) -> Bool { lock.withLock { unusableReplays?.contains(id) == false } }

        func watchReplay(_ id: UInt64, body: String, author: ReplayAuthor) {
            lock.withLock { watchedReplay = (id, body, author) }
        }

        func observeReplayUpdate(_ update: DiscordChannel.PartialMessage) {
            lock.withLock {
                guard let replay = watchedReplay, update.id == MessageSnowflake(replay.id) else { return }
                let bodyChanged = update.content.map { !$0.utf8.elementsEqual(replay.body.utf8) } ?? false
                let attributionChanged = update.author.map { !$0.username.utf8.elementsEqual(replay.author.name.utf8) } ?? false
                if bodyChanged || attributionChanged { unusableReplays?.insert(replay.id) }
            }
        }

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

    private struct PendingElection: Sendable {
        let validation: SyncCheck?
        let knownGuild: UInt64?
        let couldAct: Bool
        let session: UInt64
    }

    private enum SyncValidation {
        case pending(SyncCheck)
        case settled(UInt64?)
    }

    // The gateway actor owns each check, including after a newer check replaces it.
    private final class SyncCheck: @unchecked Sendable {
        struct Result { let guild: UInt64? }
        let establishedGuild: UInt64?
        var result: Result?

        init(establishedGuild: UInt64?) { self.establishedGuild = establishedGuild }
    }

    private enum Queued: Sendable {
        case create(PendingCreate, Task<DossierIntake?, Error>)
        case event(Gateway.Event.Payload)
    }

    private struct Backlog {
        var count = 0
        var skipped = 0
    }

    // Bound original messages at admission, leaving control events free to invalidate
    // a delivery or acknowledge a command even when all message slots are occupied.
    private static let deliveryLimit = 256
    private let pendingLimit: Int
    private var deliveryBacklog = Backlog()
    private var electionBacklog = Backlog()
    private var waitingGuilds: [GuildSnowflake: Int] = [:]
    private var pending: [MessageSnowflake: PendingCreate] = [:]
    private var delivering: [MessageSnowflake: PendingCreate] = [:]
    private var videoGuilds = Set<GuildSnowflake>()
    private var awaitingSession = false
    private var sessionVersion: UInt64 = 0
    private var sessionIsCurrent: GatewayConnection.IsCurrent?
    private let client: any DiscordClient
    private let botID: UserSnowflake
    private let store: GuildStore
    private let commands: DiscordCommands
    private let sync: DiscordSync?
    private let state: SyncStateSettings?
    private var validation: SyncValidation?
    private var validationVersion: UInt64 = 0
    private var electionWaiters: [UUID: AsyncStream<Void>.Continuation] = [:]
    private var presence: SyncPresence
    private var requestPeerPresences: PresenceRequest?
    private let presenceInterval: Duration
    private let messageHandler: Handler
    private let diagnostic: @Sendable (String) -> Void
    private var guilds: [GuildSnowflake: GuildContext] = [:]

    init(client: any DiscordClient, botID: UInt64, store: GuildStore, commands: DiscordCommands,
         sync: DiscordSync? = nil, state: SyncStateSettings? = nil, pendingLimit: Int = 4096,
         presenceInterval: Duration = .seconds(10), diagnostic: @escaping @Sendable (String) -> Void,
         messageHandler: @escaping Handler) {
        self.sync = sync
        self.state = state
        self.presence = SyncPresence(peers: state?.peers ?? [])
        self.presenceInterval = presenceInterval
        self.pendingLimit = pendingLimit
        self.client = client
        self.botID = UserSnowflake(String(botID))
        self.store = store
        self.commands = commands
        self.messageHandler = messageHandler
        self.diagnostic = diagnostic
    }

    /// Keep message delivery and guild/channel changes ordered. An interaction has a short
    /// response deadline and can be acknowledged while a webhook or reaction is rate-limited.
    func run<Events: AsyncSequence & Sendable>(_ events: Events, readiness: GatewayReadiness? = nil,
                                               connection: GatewayConnection? = nil,
                                               requestPeerPresences: PresenceRequest? = nil) async throws
        where Events.Element == Gateway.Event {
        self.requestPeerPresences = requestPeerPresences
        defer { self.requestPeerPresences = nil }
        await sync?.beginGatewayEvents()
        let presenceProbe = state.map { _ in Task { await reconcilePresence() } }
        defer { presenceProbe?.cancel() }
        let (ordered, queue) = AsyncStream<Queued>.makeStream()
        let (undecided, elections) = AsyncStream<Queued>.makeStream()
        try await withThrowingTaskGroup(of: Void.self) { group in
            group.addTask {
                try await withThrowingDiscardingTaskGroup { videos in
                    for await work in ordered {
                        if let job = try await self.process(work, allowDeferredVideo: true) {
                            videos.addTask { await job() }
                        }
                    }
                }
            }
            group.addTask {
                defer { queue.finish() }
                for await work in undecided { await self.releaseElection(work, into: queue) }
            }
            group.addTask {
                try await self.consume(events, into: queue, elections: elections, readiness: readiness, connection: connection)
            }
            while try await group.next() != nil {}
        }
    }

    private nonisolated func consume<Events: AsyncSequence & Sendable>(
        _ events: Events, into queue: AsyncStream<Queued>.Continuation, elections: AsyncStream<Queued>.Continuation,
        readiness: GatewayReadiness?, connection: GatewayConnection?
    ) async throws where Events.Element == Gateway.Event {
        try await withThrowingDiscardingTaskGroup { interactions in
            var readiness = readiness
            var session: GatewayConnection.IsCurrent?
            // Intake can end while the delivery worker or an interaction is suspended.
            defer { elections.finish() }
            do {
                for try await event in events {
                    if event.opcode == .reconnect || event.opcode == .invalidSession || event.opcode == .hello {
                        try readiness?.observe(event)
                        session = event.opcode == .hello ? connection?.receiveHello() : nil
                        await invalidateSession()
                        continue
                    }
                    if connection == nil || session?() == true { try readiness?.observe(event) }
                    guard let payload = event.data else { continue }
                    if case .interactionCreate = payload {
                        interactions.addTask { try await self.handle(payload) }
                    } else {
                        switch payload {
                        case .ready, .resumed:
                            guard connection == nil || session?() == true else { continue }
                        default: break
                        }
                        await route(payload, session: session, into: queue, elections: elections)
                    }
                }
            } catch {
                try? readiness?.clear()
                await endGatewayEvents()
                throw error
            }
            await endGatewayEvents()
            try readiness?.clear()
        }
    }

    func handle(_ payload: Gateway.Event.Payload) async throws {
        guard let work = await enqueue(payload) else { return }
        if case .create(let create, _) = work, create.waitsInElectionQueue {
            let admitted = await winsElection(create)
            finishElectionWait(create)
            guard admitted else {
                finish(create)
                return
            }
        }
        _ = try await process(work)
    }

    private func route(_ payload: Gateway.Event.Payload, session: GatewayConnection.IsCurrent?,
                       into queue: AsyncStream<Queued>.Continuation, elections: AsyncStream<Queued>.Continuation) async {
        guard let work = await enqueue(payload, session: session) else { return }
        if case .create(let create, _) = work, create.waitsInElectionQueue {
            elections.yield(work)
        } else {
            queue.yield(work)
        }
    }

    private func releaseElection(_ work: Queued, into queue: AsyncStream<Queued>.Continuation) async {
        guard case .create(let create, _) = work else { return }
        if await winsElection(create) { queue.yield(work) }
        else { finish(create) }
        finishElectionWait(create)
    }

    private func winsElection(_ create: PendingCreate) async -> Bool {
        guard let election = create.election else { return true }
        do {
            guard let guild = try await electionGuild(election), !election.couldAct else { return true }
            return create.original.guild_id != GuildSnowflake(guild)
        } catch {
            // The stream ended before the server could be identified.
            return false
        }
    }

    private func finishElectionWait(_ create: PendingCreate) {
        guard let guild = create.original.guild_id, let waiting = waitingGuilds[guild] else { return }
        waitingGuilds[guild] = waiting > 1 ? waiting - 1 : nil
    }

    /// Invalidate at intake while delivery of an unrelated message may still be suspended.
    private func enqueue(_ payload: Gateway.Event.Payload, session: GatewayConnection.IsCurrent? = nil) async -> Queued? {
        switch payload {
        case .ready, .resumed:
            guard session?() != false else { return nil }
        default: break
        }
        if state != nil { presence.observe(payload) }
        switch payload {
        case .messageCreate(let raw):
            let online = raw.guild_id.map { presence.onlinePeers(in: $0) } ?? []
            let checking = validation
            let session = sessionVersion
            if let state, raw.channel_id == ChannelSnowflake(state.channel) { await sync?.notify() }
            guard pending[raw.id] == nil, let server = raw.guild_id, let guild = UInt64(server.rawValue),
                  let author = raw.author, let user = UInt64(author.id.rawValue), author.bot != true,
                  raw.webhook_id == nil, raw.type == .default || raw.type == .reply,
                  raw.message_reference?.type != .forward, raw.flags?.contains(.hasSnapshot) != true,
                  raw.message_snapshots?.isEmpty != false else { return nil }
            var election: PendingElection?
            if let state, let sync, state.expectedGuild.map({ $0 == guild }) ?? true,
               let message = UInt64(raw.id.rawValue), let me = UInt64(botID.rawValue) {
                let couldAct = SyncElection.winner(message: message, bot: me, act: state.act, onlinePeers: online) == me
                switch checking {
                case .pending(let check):
                    if let result = check.result {
                        if result.guild == guild, !couldAct { return nil }
                        break
                    }
                    let known = await sync.potentialStateGuild
                    if let known, known != guild { break }
                    // An established guild uses the receipt-time election during revalidation.
                    if check.establishedGuild == guild, !couldAct { return nil }
                    election = PendingElection(validation: check, knownGuild: known, couldAct: couldAct, session: session)
                case .settled(let validated):
                    if validated == guild, !couldAct { return nil }
                    if validated == nil, !couldAct, awaitingSession || sessionIsCurrent?() == false {
                        election = PendingElection(validation: nil, knownGuild: nil, couldAct: false, session: session)
                    }
                case nil:
                    if !couldAct, await sync.activeGuild == guild { return nil }
                }
            }
            // A later receipt in the same server follows any unresolved earlier receipts.
            let waitsInElectionQueue = election != nil || waitingGuilds[server] != nil
            if waitsInElectionQueue {
                guard reserve(&electionBacklog) else { return nil }
                waitingGuilds[server, default: 0] += 1
            } else {
                guard reserve(&deliveryBacklog) else { return nil }
            }
            let create = PendingCreate(raw, election: election, waitsInElectionQueue: waitsInElectionQueue)
            if awaitingSession { create.loseSession() }
            pending[raw.id] = create
            let intake = await store.queueDossierIntake(guild: guild, user: user, roles: create.authorRoles,
                                                        timestamp: raw.timestamp.date, content: raw.content)
            return .create(create, intake)
        case .messageUpdate(let update):
            pending[update.id]?.observe(update)
            for create in delivering.values where create.original.channel_id == update.channel_id {
                create.observeReplayUpdate(update)
            }
            return nil
        case .messageDelete(let deletion):
            deleted(deletion.id, in: deletion.channel_id)
            return nil
        case .messageDeleteBulk(let deletion):
            for id in deletion.ids { deleted(id, in: deletion.channel_id) }
            return nil
        case .hello, .invalidSession:
            await invalidateSession()
            return nil
        case .ready, .resumed:
            invalidatePending()
            sessionVersion &+= 1
            notifyElectionWaiters()
            awaitingSession = false
            sessionIsCurrent = session
            await checkSync(payload)
            return .event(payload)
        case .guildCreate(let guild):
            if case .settled(let id?) = validation, GuildSnowflake(id) == guild.id {
                discoverPresence(in: guild.id)
            }
            return .event(payload)
        case .guildUpdate, .guildDelete, .guildRoleCreate, .guildRoleUpdate, .guildRoleDelete,
             .guildMemberAdd, .guildMemberUpdate, .guildMemberRemove, .channelCreate, .channelUpdate, .channelDelete:
            await checkSync(payload)
            return .event(payload)
        case .threadCreate, .threadUpdate, .threadDelete, .threadSyncList, .interactionCreate:
            return .event(payload)
        default:
            return nil
        }
    }

    private func checkSync(_ payload: Gateway.Event.Payload) async {
        let session = sessionVersion
        guard !awaitingSession, let sync else { return }
        let establishedGuild: UInt64?
        switch validation {
        case .settled(let guild): establishedGuild = guild
        case .pending(let check): establishedGuild = check.establishedGuild
        case nil: establishedGuild = await sync.activeGuild
        }
        guard session == sessionVersion, let checking = await sync.gatewayUpdate(payload, session: sessionIsCurrent),
              state != nil, session == sessionVersion else { return }
        validationVersion &+= 1
        let version = validationVersion
        let check = SyncCheck(establishedGuild: establishedGuild)
        validation = .pending(check)
        Task {
            let guild = await checking.value
            check.result = .init(guild: guild)
            if validationVersion == version {
                validation = .settled(guild)
                if let guild { discoverPresence(in: GuildSnowflake(guild)) }
            }
            notifyElectionWaiters()
        }
    }

    private func notifyElectionWaiters() {
        for waiter in electionWaiters.values { waiter.yield(()) }
    }

    private func electionGuild(_ election: PendingElection) async throws -> UInt64? {
        let id = UUID()
        let (updates, waiter) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        electionWaiters[id] = waiter
        defer { electionWaiters.removeValue(forKey: id) }
        waiter.yield(())
        for await _ in updates {
            try Task.checkCancellation()
            let result = election.validation?.result
            if let guild = result?.guild { return guild }
            let interrupted = election.session != sessionVersion || sessionIsCurrent?() == false
            if interrupted, election.couldAct { return nil }
            // A disconnected receipt still uses its original election once the channel is identified.
            if !election.couldAct, election.validation == nil || interrupted {
                if let guild = election.knownGuild { return guild }
                return try await sync?.waitForStateGuild()
            }
            if result != nil { return nil }
        }
        throw CancellationError()
    }

    func presenceRefused() { presence.refused() }

    private func discoverPresence(in guild: GuildSnowflake) {
        guard !awaitingSession, sessionIsCurrent?() != false, let requestPeerPresences,
              let request = presence.request(in: guild, excluding: botID) else { return }
        Task {
            guard presence.isOutstanding(request), sessionIsCurrent?() != false else { return }
            await requestPeerPresences(request)
        }
    }

    private func reconcilePresence() async {
        while presence.enabled && !Task.isCancelled {
            do { try await Task.sleep(for: presenceInterval) } catch { return }
            guard presence.enabled, !awaitingSession else { continue }
            let session = sessionVersion
            let scopedGuild: UInt64?
            switch validation {
            case .settled(let guild): scopedGuild = guild
            case nil: scopedGuild = await sync?.activeGuild
            case .pending: continue
            }
            guard let id = scopedGuild, session == sessionVersion else { continue }
            let guild = GuildSnowflake(id)
            discoverPresence(in: guild)
            for (peer, observation) in presence.observations(in: guild) {
                guard presence.enabled, !Task.isCancelled else { return }
                guard session == sessionVersion else { break }
                guard let response = try? await client.getGuildMember(guildId: guild, userId: UserSnowflake(peer)),
                      !Task.isCancelled, session == sessionVersion, response.httpResponse.status.code == 404,
                      (try? response.decodeJSONError())?.code == .unknownMember else { continue }
                presence.removeDepartedPeer(peer, from: guild, observation: observation)
            }
        }
    }

    private func deleted(_ id: MessageSnowflake, in channel: ChannelSnowflake) {
        pending[id]?.invalidate()
        guard let replayID = UInt64(id.rawValue) else { return }
        for create in delivering.values where create.original.channel_id == channel {
            create.observeDeletion(replayID)
        }
    }

    func socketClosed() async { await invalidateSession(socketClosed: true) }

    private func endGatewayEvents() async {
        await invalidateSession()
        await sync?.endGatewayEvents()
    }

    private func invalidateSession(socketClosed: Bool = false) async {
        if socketClosed, sessionIsCurrent?() == true { return }
        invalidatePending()
        guard !awaitingSession else { return }
        awaitingSession = true
        presence.resetDiscovery()
        sessionVersion &+= 1
        notifyElectionWaiters()
        validationVersion &+= 1
        let version = validationVersion
        let guild = await sync?.gatewayDisconnected(socketClosed: socketClosed)
        if validationVersion == version { validation = .settled(guild) }
    }

    private func invalidatePending() {
        for create in pending.values { create.loseSession() }
    }

    private func reserve(_ backlog: inout Backlog) -> Bool {
        guard backlog.count < pendingLimit else {
            if backlog.skipped == 0 { diagnostic("Gateway backlog limit reached. New messages cannot be counted until space opens.") }
            backlog.skipped += 1
            return false
        }
        if backlog.count == Self.deliveryLimit {
            diagnostic("Gateway delivery queue full. Processing overflow messages for counts only.")
        }
        backlog.count += 1
        return true
    }

    private func release(_ backlog: inout Backlog) {
        backlog.count -= 1
        if backlog.skipped > 0, backlog.count < pendingLimit {
            diagnostic("Message intake resumed after skipping \(backlog.skipped) messages at the backlog limit.")
            backlog.skipped = 0
        }
    }

    private func finish(_ create: PendingCreate) {
        let id = create.original.id
        guard pending[id] === create else { return }
        pending.removeValue(forKey: id)
        delivering.removeValue(forKey: id)
        if create.waitsInElectionQueue { release(&electionBacklog) }
        else { release(&deliveryBacklog) }
    }

    private func finishVideo(_ create: PendingCreate, guild: GuildSnowflake) {
        videoGuilds.remove(guild)
        finish(create)
    }

    private func process(_ work: Queued, allowDeferredVideo: Bool = false) async throws -> VideoDelivery.Job? {
        let payload: Gateway.Event.Payload
        switch work {
        case .event(let event): payload = event
        case .create(let create, let snapshot):
            let intake: DossierIntake?
            do { intake = try await snapshot.value }
            catch {
                diagnostic("Could not check initial dossier policy. Skipping recording.")
                intake = nil
            }
            // Counts stay in arrival order even when a lookup or inference is slow.
            let backlog = create.waitsInElectionQueue ? electionBacklog : deliveryBacklog
            if backlog.count > Self.deliveryLimit { create.invalidate() }
            // Only this ordered worker admits jobs. Never queue downloads behind another guild.
            let mode: VideoDelivery
            if allowDeferredVideo, let guild = create.original.guild_id {
                mode = videoGuilds.count < 2 && !videoGuilds.contains(guild) ? .deferred(create.scheduleVideo) : .linksOnly
            } else { mode = .inline }
            await handleMessage(create, intake: intake, videoDelivery: mode)
            if let job = create.takeVideo(), let guild = create.original.guild_id {
                videoGuilds.insert(guild)
                return {
                    await job()
                    await self.finishVideo(create, guild: guild)
                }
            }
            finish(create)
            return nil
        }
        switch payload {
        case .ready(let ready):
            guilds.removeAll()
            for guild in ready.guilds { try await observe(guild.id) }
        case .guildCreate(let guild):
            var context = GuildContext(owner: guild.owner_id, roles: guild.roles)
            context.boostTier = Int(guild.premium_tier.rawValue)
            context.botRoles = guild.members.first { $0.user?.id == botID }.map { Set($0.roles) }
            for channel in guild.channels + guild.threads { context.channels[channel.id] = channel }
            guilds[guild.id] = context
            try await observe(guild.id)
        case .guildUpdate(let guild):
            guilds[guild.id]?.owner = guild.owner_id
            guilds[guild.id]?.boostTier = Int(guild.premium_tier.rawValue)
            guilds[guild.id]?.roles = GuildContext(owner: guild.owner_id, roles: guild.roles).roles
        case .guildDelete(let guild):
            guilds.removeValue(forKey: guild.id)
        case .guildRoleCreate(let change), .guildRoleUpdate(let change):
            guilds[change.guild_id]?.roles[change.role.id] = change.role.permissions
        case .guildRoleDelete(let change):
            guilds[change.guild_id]?.roles.removeValue(forKey: change.role_id)
        case .guildMemberAdd(let member), .guildMemberUpdate(let member):
            if member.user.id == botID { guilds[member.guild_id]?.botRoles = Set(member.roles) }
        case .guildMemberRemove(let member):
            if member.user.id == botID { guilds[member.guild_id]?.botRoles = nil }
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
            await commands.handle(interaction, sync: sync)
        default:
            break
        }
        return nil
    }

    private func observe(_ guild: GuildSnowflake) async throws {
        guard let id = UInt64(guild.rawValue) else { return }
        try await store.observe(id)
        await commands.observeGuild(id)
    }

    private func handleMessage(_ create: PendingCreate, intake: DossierIntake?, videoDelivery: VideoDelivery) async {
        let raw = create.original
        guard let guild = raw.guild_id, let guildID = UInt64(guild.rawValue),
              let channelID = UInt64(raw.channel_id.rawValue), let messageID = UInt64(raw.id.rawValue),
              let author = raw.author, let authorID = UInt64(author.id.rawValue) else { return }
        do {
            let settings = try await store.settings(for: guildID)
            // A bypass must not cause any Discord requests, even on a cold channel cache.
            guard !MessageEligibility.bypasses(raw.content, prefix: settings.bypassPrefix) else { return }
            let context = await channelContext(for: create, guild: guild, settings: settings)
            guard settings.channelsCover == .redaction || MessageEligibility.allowsChannel(
                channelID, parent: context.parent, known: context.known, settings: settings
            ) else { return }
            var roles = create.authorRoles
            if roles == nil, settings.exclusions.contains(where: { if case .role = $0.target { true } else { false } }) {
                do {
                    let member = try await client.getGuildMember(guildId: guild, userId: author.id).decode()
                    roles = Set(member.roles.compactMap { UInt64($0.rawValue) })
                } catch {
                    diagnostic("Could not resolve author roles in guild \(guildID). Withholding role-dependent effects.")
                }
            }
            let defaultIndex = author.discriminator == "0" ? (authorID >> 22) % 6 : (UInt64(author.discriminator) ?? 0) % 5
            let message = GatewayMessage(
                guildID: guildID, channelID: channelID, messageID: messageID, authorID: authorID, content: raw.content,
                authorRoles: roles, channelKnown: context.known, boostTier: guilds[guild]?.boostTier ?? 0, videoDelivery: videoDelivery,
                timestamp: raw.timestamp.date, editedAt: raw.edited_timestamp?.date, isReply: raw.type == .reply,
                flags: UInt64(raw.flags?.rawValue ?? 0), parentID: context.parent,
                permissions: context.permissions, canReplace: context.canReplace && raw.attachments.isEmpty
                    && raw.sticker_items?.isEmpty != false && raw.stickers?.isEmpty != false && raw.poll == nil,
                reply: Self.reply(to: raw, guild: guild), username: author.username, nickname: raw.member?.nick,
                displayName: author.global_name,
                serverAvatarURL: raw.member?.avatar.map {
                    CDNEndpoint.guildMemberAvatar(guildId: guild, userId: author.id, avatar: Self.imageFile($0)).url
                },
                userAvatarURL: author.avatar.map { CDNEndpoint.userAvatar(userId: author.id, avatar: Self.imageFile($0)).url },
                defaultAvatarURL: CDNEndpoint.defaultUserAvatar(discriminator: String(defaultIndex)).url,
                watchReplay: { create.watchReplay($0, body: $1, author: $2) },
                replayIsPresent: { create.replayIsPresent($0) }, isCurrent: { create.isCurrent() }
            )
            if var eligibility = MessageEligibility.evaluate(message, settings: settings, now: Date()) {
                // Keep the receipt-time policy for queued messages, but do not record
                // while peer withdrawals can still be missing from the local store.
                let replayPending = eligibility.canRecord ? await sync?.isReplayPending(guild: guildID) == true : false
                eligibility.constrainRecording(to: replayPending ? nil : intake, for: message)
                delivering[raw.id] = create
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

    private func channelContext(for create: PendingCreate, guild: GuildSnowflake, settings: GuildSettings) async
        -> (parent: UInt64?, known: Bool, canReplace: Bool, permissions: MessagePermissions) {
        let raw = create.original
        var parent: UInt64?
        var known = false
        do {
            // An invalidated create still contributes its original counts if its channel permits it.
            let needsParent = settings.channelsCover == .everything && settings.channelMode != .all
                && !settings.channels.isEmpty && !settings.channels.contains(UInt64(raw.channel_id.rawValue) ?? 0)
            guard create.isCurrent() || needsParent || settings.dossiersEnabled else { return (nil, false, false, .init()) }
            if guilds[guild] == nil {
                let details = try await client.getGuild(id: guild).decode()
                guilds[guild] = GuildContext(owner: details.owner_id, roles: details.roles)
                guilds[guild]?.boostTier = Int(details.premium_tier.rawValue)
            }
            let channel = try await channel(raw.channel_id, guild: guild)
            var permissionChannel = channel
            if channel.isThread {
                guard let id = channel.parent_id, let parentID = UInt64(id.rawValue) else { throw ContextError.unknownChannel }
                parent = parentID
                known = true
                guard create.isCurrent() else { return (parent, true, false, .init()) }
                permissionChannel = try await self.channel(ChannelSnowflake(id), guild: guild)
            }
            known = true
            guard create.isCurrent() else { return (parent, true, false, .init()) }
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
            return (parent, true, !isOpeningPost, permissions)
        } catch {
            diagnostic("Read channel permissions failed for guild \(guild.rawValue), channel \(raw.channel_id.rawValue).")
            return (parent, known, false, MessagePermissions())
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
        let (bits, administrator) = permissionBits(guild: guild, owner: owner, bot: bot, botRoles: botRoles,
                                                  roles: roles, overwrites: overwrites)
        guard administrator || bits.contains(.viewChannel) else { return .init() }
        func has(_ permission: Permission) -> Bool { administrator || bits.contains(permission) }
        return .init(viewChannel: true, manageMessages: has(.manageMessages), manageWebhooks: has(.manageWebhooks),
                     sendMessages: has(.sendMessages), sendMessagesInThreads: has(.sendMessagesInThreads),
                     embedLinks: has(.embedLinks), addReactions: has(.addReactions), attachFiles: has(.attachFiles))
    }

    static func permissionBits(
        guild: GuildSnowflake, owner: UserSnowflake, bot: UserSnowflake, botRoles: Set<RoleSnowflake>,
        roles: [RoleSnowflake: StringBitField<Permission>], overwrites: [DiscordChannel.Overwrite]
    ) -> (StringBitField<Permission>, Bool) {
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
        return (bits, administrator)
    }
}

private extension DiscordChannel {
    var isThread: Bool { type == .publicThread || type == .privateThread || type == .announcementThread }
}

extension DiscordMessageEffects: MessageEffects {}

extension GatewayEvents {
    static func makePipeline(
        client: any DiscordClient, replayWrites: any DiscordClient, store: GuildStore, botUserID: UInt64,
        topicModel: TopicScoring = .off,
        fetcher: any VideoFetcher = LocalVideoFetcher(),
        draw: @escaping @Sendable (Int) -> Int = { Int.random(in: 0..<$0) },
        diagnostic: @escaping @Sendable (String) -> Void
    ) -> MessagePipeline {
        let replays = DiscordReplay(client: client, botUserID: botUserID, writeClient: replayWrites, log: diagnostic)
        return MessagePipeline(store: store, effects: DiscordMessageEffects(client: client, diagnostic: diagnostic), replay: { message, body in
            let author = ReplayAuthor(username: message.username, nickname: message.nickname, displayName: message.displayName,
                                      serverAvatarURL: message.serverAvatarURL, userAvatarURL: message.userAvatarURL,
                                      defaultAvatarURL: message.defaultAvatarURL)
            let source = ReplaySource(channelID: message.channelID, parentChannelID: message.parentID, messageID: message.messageID,
                                      manageMessages: message.permissions.manageMessages, manageWebhooks: message.permissions.manageWebhooks,
                                      author: author, originalContent: message.content, originalAuthorID: message.authorID,
                                      originalEditedAt: message.editedAt, isReply: message.isReply,
                                      watchReplay: { message.watchReplay($0, $1, author) },
                                      replayIsPresent: message.replayIsPresent, isCurrent: message.isCurrent)
            return await replays.deliver(source, body: body)
        }, diagnostic: diagnostic, fetcher: fetcher, topicModel: topicModel, draw: draw)
    }
}
