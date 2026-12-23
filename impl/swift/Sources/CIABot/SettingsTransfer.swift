import CIABotCore
import DiscordBM
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// Only Discord-resolved attachments reach this downloader. Never forward signed CDN URLs,
/// cookies or authorization headers to another origin. Delegate callbacks use one serial queue.
final class AttachmentDownload: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    enum Invalid: Error { case address, size, redirect }
    enum Missing: Error { case gone }
    private let maxBytes: Int
    private var buffer = Data()
    private var rejected = false
    private var completion: CheckedContinuation<Data, Error>?
    // Task cancellation may run before the continuation is installed. Do not let a
    // delegate callback race its installation or leave the caller suspended on shutdown.
    private let lock = NSLock()
    private var running: URLSessionDataTask?
    private var cancelled = false

    init(maxBytes: Int) { self.maxBytes = maxBytes }

    static func read(_ address: String) async throws -> Data {
        do {
            return try await read(address, maxBytes: ActivityDataFile.maxBytes)
        } catch Invalid.size {
            throw TransferError("The attachment exceeds 8 MiB.")
        } catch is Invalid {
            throw TransferError("Expected a Discord attachment.")
        } catch Missing.gone {
            throw TransferError("Could not download the attachment.")
        }
    }

    static func read(_ address: String, maxBytes: Int) async throws -> Data {
        try await read(address, maxBytes: maxBytes, configuration: .ephemeral)
    }

    static func read(_ address: String, maxBytes: Int, configuration: URLSessionConfiguration) async throws -> Data {
        guard let url = URL(string: address), url.scheme == "https", url.host == "cdn.discordapp.com",
              url.path.hasPrefix("/attachments/"), url.port == nil, url.user == nil, url.password == nil else {
            throw Invalid.address
        }
        let delegate = AttachmentDownload(maxBytes: maxBytes)
        configuration.timeoutIntervalForResource = 30
        configuration.urlCache = nil
        let session = URLSession(configuration: configuration, delegate: delegate, delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        let task = session.dataTask(with: url)
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                delegate.start(task, continuation: continuation)
            }
        } onCancel: { delegate.cancel() }
    }

    private func start(_ task: URLSessionDataTask, continuation: CheckedContinuation<Data, Error>) {
        lock.withLock {
            guard !cancelled else {
                continuation.resume(throwing: CancellationError())
                return
            }
            completion = continuation
            running = task
            task.resume()
        }
    }

    private func cancel() {
        let task = lock.withLock {
            cancelled = true
            return running
        }
        task?.cancel()
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        guard (dataTask.response as? HTTPURLResponse)?.statusCode == 200 else { return }
        if data.count > maxBytes - buffer.count {
            rejected = true
            dataTask.cancel()
        } else { buffer.append(data) }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: (any Error)?) {
        let completion = lock.withLock {
            defer { self.completion = nil; running = nil }
            return self.completion
        }
        let status = (task.response as? HTTPURLResponse)?.statusCode
        if status == 404 || status == 410 { completion?.resume(throwing: Missing.gone) }
        else if rejected { completion?.resume(throwing: Invalid.size) }
        else if let status, (300..<400).contains(status) {
            completion?.resume(throwing: Invalid.redirect)
        } else if error != nil || status != 200 {
            completion?.resume(throwing: TransferError("Could not download the attachment."))
        } else { completion?.resume(returning: buffer) }
    }
}

actor SettingsTransfer {
    typealias Download = @Sendable (String) async throws -> Data

    private struct Preview {
        let guild, user: UInt64
        let access: ImportAuthorization
        let bytes: Data
        let expires: ContinuousClock.Instant
    }

    private struct Reply {
        var text: String
        var files: [RawFile] = []
        var key: String?

        var payload: Payloads.EditWebhookMessage {
            let components: [Interaction.ActionRow]? = key.map { id in
                [[.button(.init(style: .danger, label: "Confirm import", custom_id: "import:confirm:\(id)")),
                  .button(.init(style: .secondary, label: "Cancel", custom_id: "import:cancel:\(id)"))]]
            }
            var content = text
            var outgoing = files
            if content.unicodeScalars.count > 2000 {
                outgoing.append(.init(data: .init(bytes: content.utf8), filename: "import-summary.txt"))
                content = "See the attached summary."
            }
            let attachments = outgoing.enumerated().map { Payloads.Attachment(index: $0.offset, filename: $0.element.filename) }
            return .init(content: content, allowed_mentions: .init(parse: [], replied_user: false),
                         components: components, files: outgoing.isEmpty ? nil : outgoing,
                         attachments: attachments.isEmpty ? nil : attachments)
        }
    }

    private let client: any DiscordClient
    private let store: GuildStore
    private let download: Download
    private let diagnostic: @Sendable (String) -> Void
    private var pending: [String: Preview] = [:]

    init(client: any DiscordClient, store: GuildStore, download: @escaping Download,
         diagnostic: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.store = store
        self.download = download
        self.diagnostic = diagnostic
    }

    /// The slash command is already deferred by DiscordCommands. A component click is a
    /// separate interaction and must also be acknowledged before a write is permitted.
    func handle(_ interaction: Interaction, request: CommandRequest? = nil, sync: DiscordSync? = nil) async {
        if request == nil {
            guard case .messageComponent(let component) = interaction.data,
                  component.component_type == .button, component.custom_id.hasPrefix("import:") else { return }
            do {
                try await client.createInteractionResponse(id: interaction.id, token: interaction.token,
                    payload: .deferredChannelMessageWithSource(isEphemeral: true)).guardSuccess()
            } catch { diagnostic("Could not acknowledge the import button."); return }
        }
        let reply: Reply
        do {
            reply = try await respond(interaction, request: request, sync: sync)
        } catch let error as TransferError {
            reply = Reply(text: error.description)
        } catch let error as CommandInputError {
            reply = Reply(text: error.description)
        } catch let error as ActivityDataFile.Invalid {
            reply = Reply(text: error.description)
        } catch GuildStore.StoreError.uncertainObservation {
            diagnostic("Could not confirm server settings before processing a transfer.")
            reply = Reply(text: DiscordCommands.uncertainObservationReply)
        } catch GuildStore.StoreError.uncertainWrite {
            diagnostic("Could not confirm a settings or activity transfer write.")
            reply = Reply(text: DiscordCommands.uncertainWriteReply)
        } catch {
            diagnostic("Could not process a settings or activity transfer.")
            reply = Reply(text: "Could not complete the transfer. Check the attachment and server access, then try again.")
        }
        do {
            try await client.updateOriginalInteractionResponse(appId: interaction.application_id, token: interaction.token,
                                                                payload: reply.payload).guardSuccess()
        } catch {
            if let key = reply.key { pending.removeValue(forKey: key) }
            diagnostic("Could not send a private transfer reply.")
        }
    }

    private func respond(_ interaction: Interaction, request: CommandRequest?, sync: DiscordSync?) async throws -> Reply {
        guard let guild = interaction.guild_id.flatMap({ UInt64($0.rawValue) }),
              let user = (interaction.member?.user ?? interaction.user).flatMap({ UInt64($0.id.rawValue) }) else {
            throw TransferError("Use this command in a server.")
        }
        if let request {
            try await store.observe(guild)
            if request.path == ["export"] { return try await export(request, sync: sync) }
            guard case .attachment(let id) = request.options["file"],
                  case .applicationCommand(let command) = interaction.data,
                  let attachment = command.resolved?.attachments?[.init(String(id))] else {
                throw TransferError("Attach a settings or data file.")
            }
            let bytes = try await download(attachment.url)
            var preview = try await process(bytes, guild: guild, sync: sync)
            if let key = preview.key {
                guard let channel = interaction.channel?.id ?? interaction.channel_id else {
                    throw TransferError("Cannot verify the import channel.")
                }
                guard pending.values.reduce(bytes.count, { $0 + $1.bytes.count }) <= 32 << 20, pending.count < 128 else {
                    throw TransferError("There are too many pending imports. Try again in a few minutes.")
                }
                let access = ImportAuthorization(application: interaction.application_id, command: command.id, channel: channel)
                pending[key] = Preview(guild: guild, user: user, access: access, bytes: bytes, expires: .now.advanced(by: .seconds(600)))
                preview.text += "\nConfirm within 10 minutes to apply this file to the latest saved values."
                Task { [weak self] in
                    try? await Task.sleep(for: .seconds(600))
                    await self?.expire(key)
                }
            }
            return preview
        }
        guard case .messageComponent(let component) = interaction.data else { throw TransferError("Invalid button.") }
        let parts = component.custom_id.split(separator: ":")
        let invalid = TransferError("This preview expired, was already used, or belongs to another moderator or server.")
        guard parts.count == 3, parts[1] == "confirm" || parts[1] == "cancel" else { throw invalid }
        let key = String(parts[2])
        guard let preview = pending[key], preview.expires > .now,
              preview.user == user, preview.guild == guild, preview.access.application == interaction.application_id,
              preview.access.channel == (interaction.channel?.id ?? interaction.channel_id) else { throw invalid }
        if parts[1] == "confirm" { try await sync?.waitForCapture(guild: guild) }
        // The preview can expire or be consumed by another click while capture is pending.
        guard preview.expires > .now, pending.removeValue(forKey: key) != nil else { throw invalid }
        if parts[1] == "cancel" { return Reply(text: "Import cancelled. Nothing was saved.") }
        return try await process(preview.bytes, guild: guild) { [client] in
            try await preview.access.check(interaction, client: client)
            guard preview.expires > .now else { throw TransferError("This preview expired. Nothing was saved.") }
        }
    }

    private func expire(_ key: String) { pending.removeValue(forKey: key) }

    private func export(_ request: CommandRequest, sync: DiscordSync?) async throws -> Reply {
        let guild = request.guildID
        let dossiers = request.boolean("dossiers") == true
        let settings: Data
        let data: Data?
        if dossiers || request.boolean("data") == true {
            if await sync?.isReplayPending(guild: guild) == true {
                throw TransferError(DiscordSync.replayPendingReply)
            }
            (settings, data) = try await SettingsFile.exportWithData(store: store, guild: guild, includeDossiers: dossiers, now: Date())
        } else {
            settings = try await SettingsFile.export(store: store, guild: guild)
            data = nil
        }
        var reply = Reply(text: "Server settings and tally definitions.",
                          files: [.init(data: .init(bytes: settings), filename: "\(request.commandName)-settings.toml")])
        if let data {
            reply.files.append(.init(data: .init(bytes: data), filename: "\(request.commandName)-data.json"))
            reply.text = "Import the settings file first, then the data file with the pause, tally counts and RAADS-R scores. Give the data file only to the person running the bot for this server."
            if dossiers {
                reply.text += " The data file also includes people’s dossier activity."
            }
        }
        return reply
    }

    static func inventory(client: any DiscordClient, guild: UInt64, requestedChannels: Set<UInt64>) async throws -> GuildInventory {
        try await collectInventory(client: client, guild: guild, requestedChannels: requestedChannels, forSync: false).0
    }

    private static let inventoryRequestTimeout: Duration = .seconds(30)

    static func syncInventory(client: any DiscordClient, guild: UInt64, requestedChannels: Set<UInt64>,
                              requestTimeout: Duration = inventoryRequestTimeout) async throws -> SyncInventory {
        do {
            let (current, failures) = try await collectInventory(client: client, guild: guild, requestedChannels: requestedChannels,
                                                                 forSync: true, requestTimeout: requestTimeout)
            return SyncInventory(current, channelFailures: failures)
        } catch {
            return SyncInventory(nil, guildFailure: try inventoryFailure(error))
        }
    }

    private struct InventoryTimeout: Error {}

    private static func inventoryRequest<Value: Sendable>(timeout: Duration, _ request: @escaping @Sendable () async throws -> Value)
        async throws -> Value {
        try Task.checkCancellation()
        let deadline = ContinuousClock.now + timeout
        let (results, continuation) = AsyncStream<Result<Value, any Error>>.makeStream(bufferingPolicy: .bufferingOldest(1))
        // DiscordBM waits on an EventLoopFuture, which can outlive Swift task cancellation.
        // Keep each task to one request so a cancelled or timed-out waiter can leave immediately.
        let operation = Task {
            do {
                try Task.checkCancellation()
                let value = try await request()
                continuation.yield(.success(value))
            } catch {
                continuation.yield(.failure(error))
            }
        }
        let timer = Task {
            try await Task.sleep(until: deadline, clock: .continuous)
            continuation.finish()
        }
        defer {
            operation.cancel()
            timer.cancel()
            continuation.finish()
        }
        return try await withTaskCancellationHandler {
            var iterator = results.makeAsyncIterator()
            let result = await iterator.next()
            try Task.checkCancellation()
            guard let result else { throw InventoryTimeout() }
            return try result.get()
        } onCancel: {
            operation.cancel()
        }
    }

    private static func collectInventory(client: any DiscordClient, guild: UInt64, requestedChannels: Set<UInt64>, forSync: Bool,
                                         requestTimeout: Duration = inventoryRequestTimeout)
        async throws -> (GuildInventory, [UInt64: SyncInventory.Failure]) {
        let id = GuildSnowflake(String(guild))
        let channels = try await inventoryRequest(timeout: requestTimeout) { try await client.listGuildChannels(guildId: id) }.decode()
        let roles = try await inventoryRequest(timeout: requestTimeout) { try await client.listGuildRoles(id: id) }.decode()
        let stickers = try await inventoryRequest(timeout: requestTimeout) { try await client.listGuildStickers(guildId: id) }.decode()
        func parse(_ raw: String) throws -> UInt64 {
            guard let id = UInt64(raw), id != 0 else { throw TransferError("Could not verify server inventory.") }
            return id
        }
        var known = try Set(channels.map { try parse($0.id.rawValue) })
        var failures: [UInt64: SyncInventory.Failure] = [:]
        // Guild channel listings omit threads, including archived ones. Never clear an
        // allowlist just because the bot could not verify a missing entry.
        let unlisted = requestedChannels.subtracting(known).sorted()
        for (index, requested) in unlisted.enumerated() {
            let target = ChannelSnowflake(String(requested))
            do {
                let response = try await inventoryRequest(timeout: requestTimeout) { try await client.getChannel(id: target) }
                if response.httpResponse.status.code == 404,
                   (try? response.httpResponse.decodeJSONError())?.code == .unknownChannel { continue }
                let channel = try response.decode()
                guard channel.id == target, let owner = channel.guild_id else {
                    throw TransferError("Invalid channel response.")
                }
                if owner == id { known.insert(requested) }
            } catch {
                let failure = try inventoryFailure(error)
                guard forSync else { throw TransferError("Could not verify channel \(requested). Nothing was saved.") }
                if error is InventoryTimeout {
                    // Stop issuing requests while the timed-out lookup may still be in flight.
                    for pending in unlisted[index...] { failures[pending] = .unavailable }
                    break
                }
                failures[requested] = failure
            }
        }
        let current = try GuildInventory(channels: known,
                                         roles: Set(roles.map { try parse($0.id.rawValue) }),
                                         stickers: Set(stickers.map { try parse($0.id.rawValue) }))
        try Task.checkCancellation()
        return (current, failures)
    }

    private static func inventoryFailure(_ error: any Error) throws -> SyncInventory.Failure {
        try Task.checkCancellation()
        if error is CancellationError { throw error }
        if error is TransferError { return .refused }
        if case DiscordHTTPError.badStatusCode(let response) = error, [400, 403, 404].contains(response.status.code) {
            return .refused
        }
        return .unavailable
    }

    private func process(_ bytes: Data, guild: UInt64, sync: DiscordSync? = nil,
                         authorize: (@Sendable () async throws -> Void)? = nil) async throws -> Reply {
        let apply = authorize != nil
        guard bytes.count <= ActivityDataFile.maxBytes else { throw TransferError("Data files must fit in 8 MiB.") }
        let body = bytes.starts(with: [0xEF, 0xBB, 0xBF]) ? bytes.dropFirst(3) : bytes[...]
        let changes, ignored, skipped: [String]
        if body.first(where: { ![9, 10, 13, 32].contains($0) }) == 0x7B {
            if await sync?.isReplayPending(guild: guild) == true {
                throw TransferError(DiscordSync.replayPendingReply)
            }
            let file = try ActivityDataFile.decode(bytes)
            try await authorize?()
            let result = try await store.importActivity(file, for: guild, now: Date(), apply: apply)
            changes = result.changes
            ignored = result.ignored
            skipped = result.skipped.map { "Unknown tally \($0)" }
        } else {
            guard bytes.count <= SettingsFile.limit else { throw TransferError("Settings files must fit in 256 KiB.") }
            let file = try SettingsImport(Data(body))
            let current = try await Self.inventory(client: client, guild: guild, requestedChannels: file.requestedChannels)
            try await authorize?()
            let result = try await file.process(store: store, guild: guild, inventory: current, apply: apply)
            changes = result.changes
            ignored = result.ignored
            skipped = result.skipped
        }
        var lines = [changes.isEmpty ? "No changes." : apply ? "Applied changes" : "Proposed changes"]
        lines += changes
        lines += ignored.map { "Ignored key \($0)" }
        lines += skipped.map { "Skipped \($0)" }
        return Reply(text: lines.joined(separator: "\n"), key: apply || changes.isEmpty ? nil : UUID().uuidString)
    }
}
