import CIABotCore
import DiscordBM
import Foundation

/// One reader/sender services catch-up, live notifications, scheduled flushes and pushes.
actor DiscordSync {
    typealias Handshake = @Sendable (_ validatedGuild: UInt64) -> Task<Void, Never>?
    private let client: any DiscordClient
    private let store: GuildStore
    private let settings: StartupSettings
    private let bot: UInt64
    private let handshake: Handshake
    private let download: SyncHistory.Download
    private let now: @Sendable () -> Date
    private let sleep: @Sendable () async throws -> Void
    private let diagnostic: @Sendable (String) -> Void
    private struct Attempt {
        let batch: SyncBatch
        let after: UInt64
        let nonce = SyncUpload.makeNonce()
        var uncertainSince: Date?
        var checkedThrough: UInt64?
    }

    private struct PushRequest {
        let expiresAt: Date
        let reply: CheckedContinuation<Bool, any Error>
    }

    // Discord interaction tokens are valid for 15 minutes.
    private static let interactionLifetime: TimeInterval = 15 * 60
    private static let expiredPush = TransferError("The sync push expired before the snapshot could be sent. Run the command again.")

    private var attempt: Attempt?
    private var firstHistoryBoundary: UInt64?
    private var validation: Task<UInt64?, Never>?
    private var generation: UInt64 = 0
    private(set) var validatedGuild: UInt64?
    private var discoveredGuild: UInt64?
    private var discoveryWaiters: [UUID: AsyncStream<UInt64>.Continuation] = [:]
    private var gatewayEnded = false
    private var capturing = false
    private var replayComplete = false
    private var captureWaiters: [UUID: (guild: UInt64, ready: AsyncStream<Void>.Continuation)] = [:]
    private var disconnected = true
    private var sessionIsCurrent: GatewayConnection.IsCurrent?
    private var stopped = false
    private var roles: Task<Void, Never>?
    private var worker: Task<Void, Never>?
    private var timer: Task<Void, Never>?
    private var wake: AsyncStream<Void>.Continuation?
    private var flushTicks: AsyncStream<Void>.Continuation?
    private var pushes: [PushRequest] = []
    private var receipt: UInt64?
    private(set) var activeGuild: UInt64?

    init(client: any DiscordClient, store: GuildStore, settings: StartupSettings, bot: UInt64,
         handshake: @escaping Handshake = { _ in nil },
         download: @escaping SyncHistory.Download = AttachmentDownload.read(_:maxBytes:),
         now: @escaping @Sendable () -> Date = Date.init,
         sleep: @escaping @Sendable () async throws -> Void = { try await Task.sleep(for: .seconds(5)) },
         diagnostic: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.store = store
        self.settings = settings
        self.bot = bot
        self.handshake = handshake
        self.download = download
        self.now = now
        self.sleep = sleep
        self.diagnostic = diagnostic
    }

    /// Intake invalidates the old delivery session without waiting for the REST checks.
    func gatewayUpdate(_ event: Gateway.Event.Payload, session: GatewayConnection.IsCurrent? = nil) -> Task<UInt64?, Never>? {
        guard !stopped, let channel = configuredChannel else { return nil }
        let scope = validatedGuild ?? settings.syncRoles?.guild ?? settings.syncState?.expectedGuild
        // Before the first channel lookup finishes, any guild may be the configured one.
        func relevant(_ guild: GuildSnowflake) -> Bool {
            scope.map { guild == GuildSnowflake($0) } ?? (validation != nil)
        }
        switch event {
        case .ready, .resumed:
            guard session?() != false else { return nil }
            sessionIsCurrent = session
            disconnected = false
        case .channelCreate(let change), .channelUpdate(let change), .channelDelete(let change):
            guard change.id == ChannelSnowflake(channel) else { return nil }
        case .guildUpdate(let change):
            guard relevant(change.id) else { return nil }
        case .guildDelete(let change):
            guard relevant(change.id) else { return nil }
        case .guildRoleCreate(let change), .guildRoleUpdate(let change):
            guard relevant(change.guild_id) else { return nil }
        case .guildRoleDelete(let change):
            guard relevant(change.guild_id) else { return nil }
        case .guildMemberAdd(let change), .guildMemberUpdate(let change):
            guard relevant(change.guild_id), change.user.id == UserSnowflake(bot) else { return nil }
        case .guildMemberRemove(let change):
            guard relevant(change.guild_id), change.user.id == UserSnowflake(bot) else { return nil }
        default: return nil
        }
        guard connected else { return nil }
        return validate(channel: channel)
    }

    func gatewayDisconnected(socketClosed: Bool = false) -> UInt64? {
        let guild = stopped || settings.syncState == nil ? nil : validatedGuild
        if socketClosed, sessionIsCurrent?() == true { return guild }
        disconnected = true
        generation &+= 1
        releaseCaptureWaiters(allowWrites: false)
        suspendDelivery()
        // Replayed MESSAGE_CREATE events arrive between HELLO and RESUMED.
        return guild
    }

    private var configuredChannel: UInt64? { settings.syncState?.channel ?? settings.syncRoles?.channel }
    private var connected: Bool { !disconnected && sessionIsCurrent?() != false }

    var potentialStateGuild: UInt64? { validatedGuild ?? settings.syncState?.expectedGuild ?? discoveredGuild }

    /// An interrupted first check may leave a receipt waiting for the channel's server.
    func waitForStateGuild() async throws -> UInt64? {
        try Task.checkCancellation()
        guard !stopped else { return nil }
        if let guild = potentialStateGuild { return guild }
        guard !gatewayEnded else { throw CancellationError() }
        let id = UUID()
        let (guilds, result) = AsyncStream<UInt64>.makeStream(bufferingPolicy: .bufferingOldest(1))
        discoveryWaiters[id] = result
        defer { discoveryWaiters.removeValue(forKey: id) }
        for await guild in guilds {
            try Task.checkCancellation()
            return guild
        }
        try Task.checkCancellation()
        if stopped { return nil }
        throw CancellationError()
    }

    func beginGatewayEvents() { gatewayEnded = false }

    func endGatewayEvents() {
        gatewayEnded = true
        finishDiscovery()
    }

    private func finishDiscovery(guild: UInt64? = nil) {
        for waiter in discoveryWaiters.values {
            if let guild { waiter.yield(guild) }
            waiter.finish()
        }
    }

    static let replayPendingReply = "This bot is catching up on server sync. Please try again shortly."

    // The initial acknowledgement must pick its visibility without waiting on I/O.
    func mayNeedReplay(guild: UInt64) -> Bool {
        settings.syncState != nil && !stopped && !replayComplete
            && (potentialStateGuild.map { $0 == guild } ?? true)
    }

    func isReplayPending(guild: UInt64) async -> Bool {
        guard let state = settings.syncState, mayNeedReplay(guild: guild) else { return false }
        if potentialStateGuild != nil { return true }
        // Before channel discovery, only a guild with a saved cursor can need replay.
        do {
            let hasCursor = try await store.syncCursor(guild: guild, channel: state.channel) != nil
            return mayNeedReplay(guild: guild) && hasCursor
        } catch {
            return mayNeedReplay(guild: guild)
        }
    }

    /// Local changes can be captured as soon as privacy is verified, even before history is available.
    func waitForCapture(guild: UInt64) async throws {
        guard settings.syncState != nil, !stopped, !capturing,
              potentialStateGuild.map({ $0 == guild }) ?? true else { return }
        if connected {
            let id = UUID()
            let (updates, ready) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingOldest(1))
            captureWaiters[id] = (guild, ready)
            defer { captureWaiters.removeValue(forKey: id) }
            for await _ in updates {
                try Task.checkCancellation()
                return
            }
        }
        try Task.checkCancellation()
        throw CommandInputError("Sync setup was interrupted. Please try again after the bot reconnects.")
    }

    private func releaseCaptureWaiters(allowWrites: Bool, except guild: UInt64? = nil) {
        for waiter in captureWaiters.values where waiter.guild != guild {
            if allowWrites { waiter.ready.yield(()) }
            waiter.ready.finish()
        }
    }

    private func discoverGuild(_ guild: UInt64, generation checking: UInt64) {
        guard !stopped else { return }
        // The channel ID identifies the same server across gateway sessions. Its
        // privacy and permissions still have to be checked in the current session.
        discoveredGuild = guild
        finishDiscovery(guild: guild)
        guard connected, checking == generation else { return }
        releaseCaptureWaiters(allowWrites: true, except: guild)
    }

    private func captureInitialized(generation checking: UInt64) throws {
        guard !stopped, connected, checking == generation else { throw CancellationError() }
        capturing = true
        releaseCaptureWaiters(allowWrites: true)
    }

    private func completeReplay(generation checking: UInt64) throws {
        guard !stopped, connected, checking == generation else { throw CancellationError() }
        replayComplete = true
    }

    @discardableResult
    func ready() async -> UInt64? {
        guard !stopped, let channel = configuredChannel else { return nil }
        disconnected = false
        return await (validation ?? validate(channel: channel)).value
    }

    private func suspendDelivery() {
        activeGuild = nil
        replayComplete = false
        wake?.finish()
        wake = nil
        roles?.cancel()
        timer?.cancel()
        worker?.cancel()
        for request in pushes { request.reply.resume(returning: false) }
        pushes.removeAll()
    }

    private func validate(channel: UInt64) -> Task<UInt64?, Never> {
        generation &+= 1
        suspendDelivery()
        if let validation { return validation }
        let task = Task { await self.reopen(channel: channel) }
        validation = task
        return task
    }

    private func reopen(channel: UInt64) async -> UInt64? {
        defer {
            validation = nil
            if !connected { releaseCaptureWaiters(allowWrites: false) }
        }
        await roles?.value
        await timer?.value
        await worker?.value
        while !stopped && connected {
            let checking = generation
            let guild: UInt64
            do {
                guild = try await SyncChannel.validate(client: client, channel: channel, bot: bot,
                    expectedGuild: validatedGuild ?? settings.syncRoles?.guild ?? settings.syncState?.expectedGuild,
                    onGuild: { await self.discoverGuild($0, generation: checking) })
            } catch {
                guard !stopped, connected else { return nil }
                guard checking == generation else { continue }
                stopped = true
                diagnostic("Sync is disabled. \(error.description)")
                finishDiscovery()
                releaseCaptureWaiters(allowWrites: true)
                await store.stopSync()
                return nil
            }
            guard !stopped, connected else { return nil }
            // Discard a successful check if a permission event arrived during it.
            guard checking == generation else { continue }
            validatedGuild = guild
            guard let state = settings.syncState else {
                roles = handshake(guild)
                return nil
            }
            let history = SyncHistory(client: client, store: store, settings: state, guild: guild, bot: bot,
                                      download: download, now: now, diagnostic: diagnostic)
            do {
                try await startHistory(history, generation: checking)
                guard !stopped, connected, checking == generation else { continue }
                activeGuild = guild
            } catch {
                guard !stopped, connected, checking == generation else { continue }
                diagnostic("Could not initialize sync history. Retrying.")
            }
            roles = handshake(guild)
            startWorker(history)
            // Election begins once privacy is confirmed, even if the first
            // channel head lookup needs another try. Push requires a cursor.
            return guild
        }
        return nil
    }

    private func startHistory(_ history: SyncHistory, generation checking: UInt64) async throws {
        // Retrying a failed head lookup must keep posts sent after election began.
        let boundary = firstHistoryBoundary ?? SyncRoleProtocol.firstID(at: now())
        firstHistoryBoundary = boundary
        try await history.start(
            before: boundary,
            onCapture: { try await self.captureInitialized(generation: checking) },
            onNewBaseline: { try await self.completeReplay(generation: checking) }
        )
    }

    private func startWorker(_ history: SyncHistory) {
        let (ticks, wake) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        self.wake = wake
        worker = Task {
            for await _ in ticks {
                guard !Task.isCancelled else { break }
                await service(history)
            }
        }
        timer = Task { [sleep] in
            while !Task.isCancelled {
                do { try await sleep() } catch { return }
                flushTicks?.yield(())
                wake.yield(())
            }
        }
        notify()
    }

    func notify() { wake?.yield(()) }

    func push(guild: UInt64, interactionCreatedAt: Date? = nil) async throws -> Bool {
        guard !stopped, connected, activeGuild == guild else { return false }
        let expiresAt = (interactionCreatedAt ?? now()).addingTimeInterval(Self.interactionLifetime)
        return try await withCheckedThrowingContinuation { continuation in
            pushes.append(PushRequest(expiresAt: expiresAt, reply: continuation))
            notify()
        }
    }

    private func checkDelivery(_ history: SyncHistory) throws {
        try Task.checkCancellation()
        guard !stopped, connected, activeGuild == history.guild else { throw CancellationError() }
    }

    private func service(_ history: SyncHistory) async {
        guard connected else { return }
        let requested = pushes
        pushes.removeAll()
        var finished = 0
        do {
            if activeGuild == nil {
                try await startHistory(history, generation: generation)
                try Task.checkCancellation()
                guard connected else { throw CancellationError() }
                activeGuild = history.guild
            }
            // Recover the last POST before normal catch-up. Unsent records need
            // an ordered read to account for withdrawals before resending.
            let retrying = attempt != nil
            if let previous = attempt { try await retry(previous, history: history) }
            // A gap keeps the inbound cursor in place. Ordinary uploads still have
            // their own retry schedule. A full replacement needs an up-to-date view.
            var caughtUp = try await read(history, allowGap: true)
            try await flush(history)
            // Edits after a failed batch belong to the next pass. Do one such pass
            // on recovery without chasing the live queue indefinitely.
            if retrying { try await flush(history) }
            if caughtUp, receipt != nil { try await read(history) }
            for request in requested {
                try checkDelivery(history)
                if try await completePush(history, caughtUp: caughtUp, expiresAt: request.expiresAt) {
                    request.reply.resume(returning: true)
                } else {
                    request.reply.resume(throwing: Self.expiredPush)
                }
                finished += 1
                notify()
                // A later push needs any snapshot or ordinary batches sent above.
                if finished < requested.count { caughtUp = try await read(history, allowGap: true) }
            }
        } catch {
            if !Task.isCancelled, connected { diagnostic("Could not complete sync delivery. Pending history and changes will be retried.") }
            for request in requested.dropFirst(finished) { request.reply.resume(throwing: error) }
        }
    }

    private func completePush(_ history: SyncHistory, caughtUp: Bool, expiresAt: Date) async throws -> Bool {
        let preparedAt = now()
        guard preparedAt < expiresAt else { return false }
        guard caughtUp, receipt == nil else {
            throw TransferError("Sync history is incomplete. Retry the push after catch-up.")
        }
        let boundary = try await store.prepareSyncDelivery(guild: history.guild, now: preparedAt, push: true,
                                                           diagnostic: diagnostic)
        try await send(boundary.batches, history: history)
        guard now() < expiresAt else { return false }
        let data = try await store.syncSnapshotData(for: boundary)
        try checkDelivery(history)
        guard now() < expiresAt else { return false }
        let snapshot = try await SyncUpload.post(data, client: client, channel: history.settings.channel,
                                                 bot: bot, nonce: SyncUpload.makeNonce(), session: sessionIsCurrent)
        receipt = snapshot
        try checkDelivery(history)
        let cursor = try await history.read(requiring: snapshot)
        await store.finishSyncRead(through: cursor)
        receipt = nil
        return true
    }

    /// Bound receipt lookups so an unavailable channel leaves time for a nonce retry.
    private func boundedLookup<Value: Sendable>(_ work: @escaping @Sendable () async throws -> Value) async throws -> Value {
        try await withThrowingTaskGroup(of: Value.self) { group in
            group.addTask(operation: work)
            group.addTask {
                try await Task.sleep(for: .seconds(20))
                throw TransferError("Sync history is taking too long. Retrying.")
            }
            defer { group.cancelAll() }
            guard let value = try await group.next() else { throw CancellationError() }
            return value
        }
    }

    private func retry(_ pending: Attempt, history: SyncHistory, whileReading: Bool = false) async throws {
        var checkingWithdrawals = false
        do {
            if let since = pending.uncertainSince {
                do {
                    if let found = try await boundedLookup({
                        try await history.findPost(nonce: pending.nonce, after: pending.checkedThrough ?? pending.after) { cursor in
                            await self.checkpointLookup(through: cursor, nonce: pending.nonce)
                        }
                    }) {
                        await accept(id: found, nonce: pending.nonce)
                        return
                    }
                } catch {
                    // Discord's short-lived nonce protects quick retries. After a
                    // long outage, require a metadata check before replaying a reset.
                    guard now().timeIntervalSince(since) < 60 else { throw error }
                    try await upload(pending, history: history)
                    return
                }
                guard attempt?.nonce == pending.nonce else { return }
                if pending.batch.hasRecords { try await store.rejectSyncUpload(pending.batch) }
                if attempt?.nonce == pending.nonce { attempt?.uncertainSince = nil }
            }
            // Earlier retries may already have removed the records from this batch.
            if pending.batch.hasRecords, try await store.nextSyncBatch(guild: history.guild, now: now())?.hasRecords == true {
                // A definite rejection needs an ordered read before resending records.
                guard !whileReading else { return }
                checkingWithdrawals = true
                try await read(history, serviceUploads: false)
                checkingWithdrawals = false
            }
            try await upload(pending, history: history)
        } catch {
            if !whileReading && !checkingWithdrawals { _ = try? await read(history) }
            throw error
        }
    }

    private func checkpointLookup(through cursor: UInt64, nonce: String) {
        guard attempt?.nonce == nonce else { return }
        attempt?.checkedThrough = cursor
    }

    @discardableResult
    private func read(_ history: SyncHistory, allowGap: Bool = false, serviceUploads: Bool = true) async throws -> Bool {
        try checkDelivery(history)
        let checking = generation
        let expected = receipt
        // Keep the ordered reader alive through upload failures and retries.
        // The worker remains the only sender.
        let (ticks, tick) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        if serviceUploads { flushTicks = tick }
        defer { flushTicks = nil }
        async let progress: UInt64 = {
            defer { tick.finish() }
            return try await history.read { id, nonce in await self.accept(id: id, nonce: nonce) }
        }()
        var uploadFailure: (any Error)?
        for await _ in ticks {
            do {
                if let pending = attempt {
                    try await retry(pending, history: history, whileReading: true)
                } else {
                    try await flush(history)
                }
                if attempt == nil { uploadFailure = nil }
            } catch {
                try checkDelivery(history)
                uploadFailure = error
            }
        }
        let caughtUp: Bool
        do {
            let cursor = try await progress
            await store.finishSyncRead(through: cursor)
            if let expected, cursor < expected {
                // A deleted receipt may be newer than every remaining history message.
                guard try await history.confirmsDeletion(of: expected) else {
                    throw TransferError("The sync message has not appeared in channel history yet.")
                }
                try checkDelivery(history)
                if receipt == expected { receipt = nil }
            }
            // A tick may have sent another batch after the final page was fetched.
            if let receipt, cursor >= receipt { self.receipt = nil }
            // A successful ordered read has applied the saved cursor's backlog.
            try checkDelivery(history)
            try completeReplay(generation: checking)
            caughtUp = true
        } catch {
            try checkDelivery(history)
            guard allowGap else { throw error }
            diagnostic("Sync history is incomplete. Retrying from the saved position.")
            caughtUp = false
        }
        if let uploadFailure { throw uploadFailure }
        return caughtUp
    }

    private func accept(id: UInt64, nonce: String) async {
        guard let sent = attempt, sent.nonce == nonce, id > sent.after else { return }
        attempt = nil
        receipt = id
        await store.acknowledgeSync(sent.batch, message: id)
    }

    private func flush(_ history: SyncHistory) async throws {
        try checkDelivery(history)
        let delivery = try await store.prepareSyncDelivery(guild: history.guild, now: now(), diagnostic: diagnostic)
        try await send(delivery.batches, history: history)
    }

    private func send(_ batches: [SyncBatch], history: SyncHistory) async throws {
        for batch in batches {
            try checkDelivery(history)
            let cursor = try await store.syncCursor(guild: history.guild, channel: history.settings.channel) ?? 0
            let pending = Attempt(batch: batch, after: cursor)
            attempt = pending
            try await upload(pending, history: history)
        }
    }

    private func upload(_ pending: Attempt, history: SyncHistory) async throws {
        try checkDelivery(history)
        // A concurrent history read can observe and acknowledge this nonce.
        guard attempt?.nonce == pending.nonce else { return }
        let firstAttempt = attempt?.uncertainSince == nil
        guard let data = try await store.syncUploadData(for: pending.batch, uncertain: !firstAttempt) else {
            guard attempt?.nonce == pending.nonce else { return }
            attempt = nil
            await store.acknowledgeSync(pending.batch)
            return
        }
        try checkDelivery(history)
        guard attempt?.nonce == pending.nonce else { return }
        if firstAttempt { attempt?.uncertainSince = now() }
        // A new POST can make this nonce visible in history, so restart any lookup.
        attempt?.checkedThrough = nil
        do {
            let id = try await SyncUpload.post(data, client: client, channel: history.settings.channel,
                                               bot: bot, nonce: pending.nonce, session: sessionIsCurrent)
            await accept(id: id, nonce: pending.nonce)
        } catch let refusal as SyncUpload.Rejected {
            if firstAttempt, attempt?.nonce == pending.nonce {
                attempt?.uncertainSince = nil
                try await store.rejectSyncUpload(pending.batch)
            }
            throw refusal
        }
    }

    func shutdown() async {
        stopped = true
        finishDiscovery()
        releaseCaptureWaiters(allowWrites: false)
        suspendDelivery()
        validation?.cancel()
        _ = await validation?.value
        await roles?.value
        await timer?.value
        await worker?.value
        await store.stopSync()
    }
}
