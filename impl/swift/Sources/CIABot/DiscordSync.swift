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
    private var checked = false
    private var stopped = false
    private var roles: Task<Void, Never>?
    private var worker: Task<Void, Never>?
    private var timer: Task<Void, Never>?
    private var wake: AsyncStream<Void>.Continuation?
    private var pushes: [CheckedContinuation<Bool, any Error>] = []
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

    @discardableResult
    func ready() async -> UInt64? {
        guard !stopped else { return nil }
        guard !checked else {
            notify()
            return activeGuild
        }
        checked = true
        guard let channel = settings.syncState?.channel ?? settings.syncRoles?.channel else { return nil }
        let guild: UInt64
        do {
            guild = try await SyncChannel.validate(client: client, channel: channel, bot: bot,
                                                   expectedGuild: settings.syncRoles?.guild ?? settings.syncState?.expectedGuild)
        } catch {
            diagnostic("Sync is disabled. \(error.description)")
            return nil
        }
        guard !stopped else { return nil }
        roles = handshake(guild)
        guard let state = settings.syncState else { return nil }
        let history = SyncHistory(client: client, store: store, settings: state, guild: guild, bot: bot,
                                  download: download, now: now, diagnostic: diagnostic)
        do {
            try await history.start()
            guard !stopped else { await store.stopSync(); return nil }
            activeGuild = guild
        } catch {
            diagnostic("Could not initialize sync history. Retrying.")
        }
        guard !stopped else { return nil }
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
                wake.yield(())
            }
        }
        notify()
        return activeGuild
    }

    func notify() { wake?.yield(()) }

    func push(guild: UInt64) async throws -> Bool {
        guard !stopped, activeGuild == guild else { return false }
        return try await withCheckedThrowingContinuation { continuation in
            pushes.append(continuation)
            notify()
        }
    }

    private func service(_ history: SyncHistory) async {
        // Take the pending commands at the start of the cycle. Arrivals while an HTTP
        // request is suspended leave another wake buffered for the next cycle.
        let requested = pushes
        pushes.removeAll()
        var finished = 0
        do {
            if activeGuild == nil {
                try await history.start()
                try Task.checkCancellation()
                activeGuild = history.guild
            }
            try await read(history)
            try await flush(history)
            for request in requested {
                try Task.checkCancellation()
                // An edit between the last batch and the snapshot makes the store return nil.
                // Both checking the queue and capturing the snapshot happen in the store.
                while true {
                    if let data = try await store.syncPushData(guild: history.guild, now: now()) {
                        receipt = try await post(data, channel: history.settings.channel)
                        try await read(history)
                        break
                    }
                    try await flush(history)
                }
                finished += 1
                request.resume(returning: true)
            }
        } catch {
            if !Task.isCancelled { diagnostic("Could not complete sync delivery. Pending channel history and changes will be retried.") }
            for request in requested.dropFirst(finished) { request.resume(throwing: error) }
        }
    }

    private func read(_ history: SyncHistory) async throws {
        let cursor = try await history.read()
        if let receipt, cursor < receipt {
            throw TransferError("The sync message has not appeared in channel history yet.")
        }
        receipt = nil
    }

    private func flush(_ history: SyncHistory) async throws {
        while let batch = try await store.nextSyncBatch(guild: history.guild, now: now()) {
            try Task.checkCancellation()
            receipt = try await post(batch.data, channel: history.settings.channel)
            await store.acknowledgeSync(batch)
            try await read(history)
        }
    }

    private func post(_ data: Data, channel: UInt64) async throws -> UInt64 {
        guard data.count <= ActivityDataFile.maxBytes else { throw TransferError("The sync attachment exceeds 8 MiB.") }
        let file = RawFile(data: .init(bytes: data), filename: "sync.json")
        let payload = Payloads.CreateMessage(content: "CIABot sync", allowed_mentions: .init(parse: [], replied_user: false),
                                             files: [file], attachments: [.init(index: 0, filename: "sync.json")])
        let response = try await client.createMessage(channelId: ChannelSnowflake(channel), payload: payload).decode()
        guard response.channel_id == ChannelSnowflake(channel), response.author?.id == UserSnowflake(bot),
              let id = UInt64(response.id.rawValue), id > 0 else { throw TransferError("Invalid sync message receipt.") }
        return id
    }

    func shutdown() async {
        stopped = true
        wake?.finish()
        roles?.cancel()
        timer?.cancel()
        worker?.cancel()
        for request in pushes { request.resume(returning: false) }
        pushes.removeAll()
        await roles?.value
        await timer?.value
        await worker?.value
        activeGuild = nil
        await store.stopSync()
    }
}
