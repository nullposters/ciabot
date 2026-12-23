import CIABotCore
import DiscordBM
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import Testing

@testable import CIABot

@Suite struct SyncDeliveryTests {
    @Test("Timer ticks send local changes during a slow download, but a push waits for ordered history",
          arguments: [2, 100])
    func flushesWhileCatchingUp(backlog: Int) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        let channel = TestSyncChannel()
        // A full page picks up the new receipts during this read. A short page needs another read.
        let empty = Data(#"{"ciabot_sync":1,"server":"2","events":[]}"#.utf8)
        for _ in 1..<backlog { await channel.appendPeerPost(empty) }
        let last = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
        let head = await channel.appendPeerPost(last)
        let (paused, resume) = AsyncStream<Void>.makeStream()
        let (ticks, clock) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, limit in
                                   let data = try await channel.download(address, limit: limit)
                                   if address.hasSuffix("/102") { for await _ in paused {} }
                                   try Task.checkCancellation()
                                   return data
                               }, sleep: {
                                   for await _ in ticks { return }
                                   throw CancellationError()
                               }, diagnostic: { Issue.record("\($0)") })
        #expect(await sync.ready() == 2)
        let stalled = try await eventually { await channel.reads == 2 }
        #expect(stalled)
        let push = Task { try await sync.push(guild: 2) }
        for score in 1...2 {
            try await store.setRaadsScore(score, for: 2, user: 50)
            clock.yield(())
            let sent = try await eventually { await channel.uploads.count == score }
            #expect(sent)
            if !sent { break }
        }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 101)
        let early = await channel.uploads
        #expect(try early.map { try firstEvent(in: $0)["score"] as? Int } == [1, 2])

        resume.finish()
        #expect(try await push.value)
        let uploads = await channel.uploads
        #expect(try uploads.map { try firstEvent(in: $0)["type"] as? String } == ["raads", "raads", "state"])
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        #expect(try await store.raadsScore(for: 2, user: 50) == 2)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == head + 3)
        #expect(await channel.reads == backlog + 3)
        clock.finish()
        await sync.shutdown()
        try await store.close()
    }

    @Test("A failed initial head lookup keeps elected credits and command edits until delivery")
    func capturesChangesBeforeFirstCursor() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let now = clock.now()
        let source = SyncRoleProtocol.firstID(at: now)
        try await store.observe(2)
        try await store.updateSettings(for: 2) { $0.dossiersEnabled = true }
        try await store.enlist(for: 2, user: 8, at: now) { _ in true }
        let token = try #require(try await store.enlistment(for: 2, user: 8))
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            if case .api(.listMessages) = call.request.endpoint, clock.now() == now { return .init(503) }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == nil)
        try await store.recordMatch("js", for: 2, originalAuthorID: 8, at: now, messageID: source)
        try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                      scored: false, interest: nil, messageID: source) { _ in true }
        try await store.setRaadsScore(80, for: 2, user: 8)
        #expect(try await sync.push(guild: 2) == false)
        #expect(await channel.uploads.isEmpty)

        clock.advance(by: 5)
        await sync.notify()
        let delivered = try await eventually { try await store.syncCursor(guild: 2, channel: 1) == 101 }
        #expect(delivered)
        let uploads = await channel.uploads
        #expect(uploads.count == 1)
        let data = try #require(uploads.first)
        let json = try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        let events = try #require(json["events"] as? [[String: Any]])
        #expect(events.compactMap { $0["type"] as? String } == ["count", "record", "raads"])
        #expect(try await store.leaderboard("js", for: 2).entries.first?.count == 1)
        #expect(try await store.dossier(for: 2, user: 8, now: now)?.days.values.first?.messages == 1)
        await sync.shutdown()
        try await store.close()
    }

    @Test("Peer state and counts posted during the first history outage are replayed", arguments: [false, true])
    func replaysPeerPostsBeforeFirstCursor(reconnect: Bool) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let start = clock.now()
        let boundary = SyncRoleProtocol.firstID(at: start)
        try await store.observe(2)
        let file = String(decoding: try await SettingsFile.export(store: store, guild: 2), as: UTF8.self)
        let old = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"10","score":60}]}"#.utf8)
        let channel = TestSyncChannel(peerPost: (Int(boundary) - 1, old))
        let client = RecordingDiscordClient { call in
            if case .api(.listMessages) = call.request.endpoint, clock.now() == start { return .init(503) }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == nil)
        if reconnect { _ = await sync.gatewayDisconnected() }

        let state = try JSONSerialization.data(withJSONObject: ["ciabot_sync": 1, "server": "2", "events": [
            ["type": "state", "settings": file, "data": ["ciabot_data": 1, "raads": [["user": "11", "score": 80]]]]
        ]])
        await channel.appendPeerPost(state)
        let count = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"count","tally":"js","user":"11","message":"\#(boundary)","at":\#(start.timeIntervalSince1970)}
            ]}
            """#.utf8)
        let latest = await channel.appendPeerPost(count)

        clock.advance(by: 5)
        if reconnect { #expect(await sync.ready() == 2) }
        await sync.notify()
        let caughtUp = try await eventually { try await store.syncCursor(guild: 2, channel: 1) == latest }
        #expect(caughtUp)
        #expect(try await store.raadsScore(for: 2, user: 11) == 80)
        #expect(try await store.leaderboard("js", for: 2).entries.first?.count == 1)
        #expect(await channel.reads == 2)
        await sync.shutdown()
        try await store.close()
    }

    @Test(arguments: [404, 410])
    func missingSnapshotFailsPushAfterSavingTheCursor(status: Int) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, maxBytes in
                                   if !address.hasSuffix("/101") { return try await channel.download(address, limit: maxBytes) }
                                   let configuration = URLSessionConfiguration.ephemeral
                                   configuration.protocolClasses = [MissingSyncAttachment.self]
                                   return try await AttachmentDownload.read("https://cdn.discordapp.com/attachments/1/\(status)",
                                                                            maxBytes: maxBytes, configuration: configuration)
                               }, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        await #expect(throws: TransferError.self) { try await sync.push(guild: 2) }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 101)
        let uploads = await channel.uploads
        #expect(uploads.count == 1)
        let first = try #require(uploads.first)
        #expect(try firstEvent(in: first)["type"] as? String == "state")

        let sibling = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
        await channel.appendPeerPost(sibling)
        await sync.notify()
        let caughtUp = try await eventually { try await store.syncCursor(guild: 2, channel: 1) == 102 }
        #expect(caughtUp)
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        await sync.shutdown()
        try await store.close()
    }

    @Test("Interrupted receipt lookups resume across pages after Discord's nonce expires", arguments: [true, false])
    func resumesInterruptedReceiptLookup(accepted: Bool) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let start = clock.now()
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        try await store.setRaadsScore(80, for: 2, user: 50)
        let channel = TestSyncChannel(firstUploadFailure: accepted ? .responseLost : .notAccepted)
        let peer = Data(#"{"ciabot_sync":1,"server":"2","events":[]}"#.utf8)
        for _ in 1...200 { await channel.appendPeerPost(peer) }
        let client = RecordingDiscordClient { call in
            let cursor = call.request.queries.first { $0.0 == "after" }?.1
            switch (clock.now().timeIntervalSince(start), cursor) {
            case (600, "200"), (605, "300"): throw URLError(.timedOut)
            default: return try await channel.respond(call)
            }
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, _ in
                                   #expect(address.hasSuffix("/101"))
                                   throw URLError(.timedOut)
                               }, now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        let attempted = try await eventually { await channel.uploads.count == 1 }
        #expect(attempted)

        // Each receipt lookup times out on a later page. Inbound reads remain blocked at 101.
        for (delay, checkedFrom, interruptedAt) in [(600.0, "100", "200"), (5.0, "200", "300")] {
            clock.advance(by: delay)
            let priorCalls = await client.calls.count
            await #expect(throws: URLError.self) { try await sync.push(guild: 2) }
            let cursors = await client.calls.dropFirst(priorCalls).compactMap { call in
                call.request.queries.first { $0.0 == "after" }?.1
            }
            #expect(cursors == [checkedFrom, interruptedAt, "100"])
            #expect(await channel.uploads.count == 1)
            #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        }

        clock.advance(by: 5)
        let priorCalls = await client.calls.count
        await sync.notify()
        let acknowledged = try await eventually { try await store.nextSyncBatch(guild: 2, now: clock.now()) == nil }
        #expect(acknowledged)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        let nonces = await channel.uploadNonces
        #expect(nonces.count == (accepted ? 1 : 2))
        #expect(Set(nonces).count == 1)
        let firstResumedCall = await client.calls.dropFirst(priorCalls).first
        #expect(firstResumedCall?.request.queries.contains { $0.0 == "after" && $0.1 == "300" } == true)
        await sync.shutdown()
        try await store.close()
    }

    @Test("An expired nonce needs a receipt check after an ambiguous POST, while a refusal can retry immediately",
          arguments: [true, false])
    func longMetadataOutage(accepted: Bool) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let start = clock.now()
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        try await store.setRaadsScore(80, for: 2, user: 50)
        let channel = TestSyncChannel(firstUploadFailure: accepted ? .responseLost : nil)
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.listMessages) where clock.now().timeIntervalSince(start) < 900: return .init(503)
            case .api(.createMessage) where !accepted && clock.now() == start: return .init(403)
            default: return try await channel.respond(call)
            }
        }
        let (failures, signal) = AsyncStream<Void>.makeStream()
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) },
                               diagnostic: { if $0.contains("Could not complete sync delivery") { signal.finish() } })
        #expect(await sync.ready() == 2)
        let timeout = Task {
            do { try await Task.sleep(for: .seconds(5)) } catch { return }
            Issue.record("The failed POST was not observed")
            signal.finish()
        }
        for await _ in failures {}
        timeout.cancel()
        clock.advance(by: 600)
        await #expect(throws: (any Error).self) { try await sync.push(guild: 2) }
        #expect(await channel.uploads.count == 1)
        clock.advance(by: 600)
        await sync.notify()
        let caughtUp = try await eventually { try await store.syncCursor(guild: 2, channel: 1) == 101 }
        #expect(caughtUp)
        #expect(await channel.uploads.count == 1)
        #expect(try await store.nextSyncBatch(guild: 2, now: clock.now()) == nil)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A rejected upload never publishes a score or imported dossier withdrawn before retry",
          arguments: [false, true])
    func forgetReplacementBeforeRetry(dossier: Bool) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let start = clock.now()
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        if dossier {
            let day = Int(start.timeIntervalSince1970 / 86_400)
            let data = Data(#"""
                {"ciabot_data":1,"dossiers":[{"user":"50","enlisted":1700000000,
                 "days":[{"day":\#(day),"totals":{"messages":7}}]}]}
                """#.utf8)
            _ = try await store.importActivity(ActivityDataFile.decode(data), for: 2, now: start, apply: true)
        } else {
            try await store.setRaadsScore(80, for: 2, user: 50)
        }
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            if !call.files.isEmpty && clock.now() == start { return .init(403) }
            return try await channel.respond(call)
        }
        let (failures, signal) = AsyncStream<Void>.makeStream()
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) },
                               diagnostic: { if $0.contains("Could not complete sync delivery") { signal.finish() } })
        #expect(await sync.ready() == 2)
        let timeout = Task {
            do { try await Task.sleep(for: .seconds(5)) } catch { return }
            Issue.record("The refused POST was not observed")
            signal.finish()
        }
        for await _ in failures {}
        timeout.cancel()
        let refused = try #require(await client.calls.last { !$0.files.isEmpty })
        let file = try #require(refused.files.first)
        let original = try firstEvent(in: Data(file.data.readableBytesView))
        if dossier {
            let days = try #require(original["days"] as? [[String: Any]])
            #expect(days.count == 1)
            try #require(try await store.forget(for: 2, user: 50))
        } else {
            #expect(original["score"] as? Int == 80)
            try #require(try await store.forgetRaadsScore(for: 2, user: 50))
        }
        clock.advance(by: 5)
        await sync.notify()
        let drained = try await eventually {
            guard await !channel.uploads.isEmpty else { return false }
            return try await store.nextSyncBatch(guild: 2, now: clock.now()) == nil
        }
        #expect(drained)
        let accepted = await channel.uploads
        try #require(!accepted.isEmpty)
        if dossier {
            for attachment in accepted {
                let event = try firstEvent(in: attachment)
                #expect(event["type"] as? String == "dossier")
                #expect(event["user"] as? String == "50")
                #expect(event["enlisted"] is NSNull)
                #expect(event["days"] == nil)
            }
        } else {
            let body = try refused.json(as: [String: Any].self)
            #expect(try accepted.allSatisfy { try firstEvent(in: $0)["score"] is NSNull })
            #expect(await channel.uploadNonces.first == body["nonce"] as? String)
        }
        await sync.shutdown()
        try await store.close()
    }

    @Test("A rejected upload drops forgotten records before retrying other events",
          arguments: [false, true], [false, true])
    func forgetBeforeRetry(mixed: Bool, firstRetrySucceeds: Bool) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let now = clock.now()
        let source = SyncRoleProtocol.firstID(at: now)
        try await store.observe(2)
        try await store.updateSettings(for: 2) { $0.dossiersEnabled = true }
        try await store.enlist(for: 2, user: 8, at: now) { _ in true }
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        let token = try #require(try await store.enlistment(for: 2, user: 8))
        try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                      scored: false, interest: nil, messageID: source) { _ in true }
        if mixed { try await store.setRaadsScore(80, for: 2, user: 50) }
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            if !call.files.isEmpty && clock.now().timeIntervalSince(now) < 5 { return .init(403) }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               now: clock.now, sleep: { try await Task.sleep(for: .seconds(600)) },
                               diagnostic: { if $0.contains("Could not complete sync delivery") { clock.advance(by: 1) } })
        #expect(await sync.ready() == 2)
        let attempted = try await eventually { clock.now() > now }
        try #require(attempted)
        let original = try #require(await client.calls.compactMap { $0.files.first }.first)
        let record = try firstEvent(in: Data(original.data.readableBytesView))
        await channel.appendPeerPost(Data(#"""
            {"ciabot_sync":1,"server":"2","events":[{"type":"dossier","user":"8","enlisted":null},
             {"type":"dossier","user":"8","enlisted":1800000000}]}
            """#.utf8))
        await channel.appendPeerPost(try JSONSerialization.data(withJSONObject: [
            "ciabot_sync": 1, "server": "2", "events": [record]
        ]))
        if firstRetrySucceeds { clock.advance(by: 5) }
        await sync.notify()
        let caughtUp = try await eventually { (try await store.syncCursor(guild: 2, channel: 1) ?? 0) >= 102 }
        try #require(caughtUp)
        #expect(try await store.dossier(for: 2, user: 8, now: now)?.days.isEmpty == true)
        clock.advance(by: 5)
        await sync.notify()
        let drained = try await eventually { try await store.nextSyncBatch(guild: 2, now: now) == nil }
        #expect(drained)
        let sent = await channel.uploads
        #expect(sent.count == (mixed ? 1 : 0))
        #expect(try await store.dossier(for: 2, user: 8, now: now)?.days.isEmpty == true)
        if let data = sent.first {
            let json = try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
            let events = try #require(json["events"] as? [[String: Any]])
            #expect(events.compactMap { $0["type"] as? String } == ["raads"])
        }
        await sync.shutdown()
        try await store.close()
    }

    @Test("Rejected uploads keep retrying without restarting a slow ordered download")
    func uploadRejectionsDuringDownload() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        try await store.setRaadsScore(80, for: 2, user: 50)
        let channel = TestSyncChannel()
        let (blocked, resume) = AsyncStream<Void>.makeStream()
        let (ticks, timer) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            if case .api(.createMessage) = call.request.endpoint { return .init(403) }
            return try await channel.respond(call)
        }
        func attempts() async -> Int {
            await client.calls.filter { call in
                if case .api(.createMessage) = call.request.endpoint { return true }
                return false
            }.count
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, limit in
                                   let data = try await channel.download(address, limit: limit)
                                   for await _ in blocked {}
                                   try Task.checkCancellation()
                                   return data
                               }, sleep: {
                                   for await _ in ticks { return }
                                   throw CancellationError()
                               }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        #expect(try await eventually { await attempts() == 1 })
        let post = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
        await channel.appendPeerPost(post)
        await sync.notify()
        #expect(try await eventually { await channel.reads == 1 })
        let previous = await attempts()
        timer.yield(())
        #expect(try await eventually { await attempts() > previous })
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        resume.finish()
        #expect(try await eventually { try await store.syncCursor(guild: 2, channel: 1) == 101 })
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        #expect(await channel.reads == 1)
        #expect(try await store.nextSyncBatch(guild: 2, now: Date()) != nil)
        timer.finish()
        await sync.shutdown()
        try await store.close()
    }

    @Test func retriesAnOutstandingPostWhileHistoryRemainsUnavailable() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        try await store.setRaadsScore(80, for: 2, user: 50)
        let channel = TestSyncChannel(firstUploadFailure: .notAccepted)
        let client = RecordingDiscordClient { call in
            if case .api(.listMessages) = call.request.endpoint { return .init(503) }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        let attempted = try await eventually { await channel.uploads.count == 1 }
        #expect(attempted)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        #expect(try await store.nextSyncBatch(guild: 2, now: Date()) != nil)

        await sync.notify()
        let sent = try await eventually {
            guard await channel.uploads.count == 2 else { return false }
            return try await store.nextSyncBatch(guild: 2, now: Date()) == nil
        }
        #expect(sent)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        #expect(await channel.reads == 0)
        let uploads = await channel.uploads
        let nonces = await channel.uploadNonces
        #expect(uploads.count == 2 && uploads.first == uploads.last)
        #expect(nonces.count == 2 && nonces.first == nonces.last)
        await sync.shutdown()
        try await store.close()
    }

    @Test("An expired push queued during catch-up leaves a newer push intact")
    func expiredDuringCatchUp() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        let start = clock.now()
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        let channel = TestSyncChannel()
        let peer = await channel.appendPeerPost(
            Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
        )
        let (paused, resume) = AsyncStream<Void>.makeStream()
        let (enqueued, signal) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, limit in
                                   let data = try await channel.download(address, limit: limit)
                                   if address.hasSuffix("/\(peer)") { for await _ in paused {} }
                                   return data
                               }, now: clock.now,
                               sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { Issue.record("\($0)") })
        try #require(await sync.ready() == 2)
        try #require(try await eventually { await channel.reads == 1 })

        var requests = enqueued.makeAsyncIterator()
        let expired = Task { try await queuePush(on: sync, at: start, signal: signal) }
        _ = await requests.next()
        clock.advance(by: 901)
        let fresh = Task { try await queuePush(on: sync, at: clock.now(), signal: signal) }
        _ = await requests.next()
        // Wait for the final enqueue on the sync actor before releasing the download.
        #expect(await sync.activeGuild == 2)
        #expect(await channel.uploads.isEmpty)
        resume.finish()

        await #expect(throws: TransferError.self) { try await expired.value }
        #expect(try await fresh.value)
        let uploads = await channel.uploads
        #expect(try uploads.map { try firstEvent(in: $0)["type"] as? String } == ["state"])
        #expect(try await store.syncCursor(guild: 2, channel: 1) == peer + 1)
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A moderator push expires if its ordinary batches outlive the interaction")
    func expiredAfterOrdinaryDelivery() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        let clock = DeliveryClock()
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100, now: clock.now)
        let channel = TestSyncChannel()
        await channel.appendPeerPost(Data(#"{"ciabot_sync":1,"server":"2","events":[]}"#.utf8))
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.listMessages):
                if call.request.queries.contains(where: { $0.0 == "after" && $0.1 == "101" }),
                   await channel.uploads.isEmpty {
                    try await store.setRaadsScore(80, for: 2, user: 50)
                }
            case .api(.createMessage):
                if await channel.uploads.isEmpty {
                    // The edit made during the pre-push flush belongs to the push's batch.
                    try await store.setRaadsScore(81, for: 2, user: 50)
                } else if await channel.uploads.count == 1 {
                    clock.advance(by: 901)
                }
            default: break
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: channel.download, now: clock.now,
                               sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        try #require(await sync.ready() == 2)
        try #require(try await eventually { try await store.syncCursor(guild: 2, channel: 1) == 101 })
        await #expect(throws: TransferError.self) { try await sync.push(guild: 2) }
        let uploads = await channel.uploads
        #expect(try uploads.map { try firstEvent(in: $0)["score"] as? Int } == [80, 81])
        #expect(try await sync.push(guild: 2))
        #expect(try await channel.uploads.map { try firstEvent(in: $0)["type"] as? String } == ["raads", "raads", "state"])
        await sync.shutdown()
        try await store.close()
    }

    @Test func snapshotProceedsWhileOrdinaryUploadsKeepReceivingNewEdits() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        try await store.setRaadsScore(1, for: 2, user: 50)
        let channel = TestSyncChannel()
        let edits = UploadEdits(store: store)
        let client = RecordingDiscordClient { call in
            if let file = call.files.first {
                let event = try firstEvent(in: Data(file.data.readableBytesView))
                try await edits.writeDuringUpload(isSnapshot: event["type"] as? String == "state")
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        let watchdog = Task {
            do { try await Task.sleep(for: .seconds(8)) } catch { return }
            await sync.shutdown()
        }
        defer { watchdog.cancel() }
        #expect(try await sync.push(guild: 2))
        let injected = await edits.ordinaryEdits
        #expect(injected > 0 && injected < UploadEdits.editLimit)

        await sync.notify()
        let flushed = try await eventually {
            guard let last = await channel.uploads.last, try firstEvent(in: last)["score"] as? Int == UploadEdits.lateScore else {
                return false
            }
            return try await store.nextSyncBatch(guild: 2, now: Date()) == nil
        }
        #expect(flushed)
        let events = try await channel.uploads.map { try firstEvent(in: $0) }
        let state = try #require(events.firstIndex { $0["type"] as? String == "state" })
        #expect(events[..<state].contains { $0["type"] as? String == "raads" })
        #expect(events.dropFirst(state + 1).contains { $0["score"] as? Int == UploadEdits.lateScore })
        #expect(try await store.raadsScore(for: 2, user: 50) == UploadEdits.lateScore)
        await sync.shutdown()
        try await store.close()
    }

    private func settings() throws -> StartupSettings {
        try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": "false"])
    }

    private func queuePush(on sync: isolated DiscordSync, at createdAt: Date,
                           signal: AsyncStream<Void>.Continuation) async throws -> Bool {
        signal.yield(())
        return try await sync.push(guild: 2, interactionCreatedAt: createdAt)
    }

    private func eventually(_ predicate: () async throws -> Bool) async throws -> Bool {
        let deadline = ContinuousClock.now + .seconds(5)
        while !(try await predicate()) {
            guard ContinuousClock.now < deadline else { return false }
            try await Task.sleep(for: .milliseconds(5))
        }
        return true
    }
}

private final class DeliveryClock: @unchecked Sendable {
    private let lock = NSLock()
    private var instant = Date(timeIntervalSince1970: 1_800_000_000)

    func now() -> Date { lock.withLock { instant } }

    func advance(by seconds: TimeInterval) {
        lock.withLock { instant = instant.addingTimeInterval(seconds) }
    }
}

private func firstEvent(in data: Data) throws -> [String: Any] {
    let json = try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
    return try #require((json["events"] as? [[String: Any]])?.first)
}

private actor UploadEdits {
    static let editLimit = 24
    static let lateScore = 200

    let store: GuildStore
    private(set) var ordinaryEdits = 0
    private var capturedSnapshot = false

    init(store: GuildStore) { self.store = store }

    func writeDuringUpload(isSnapshot: Bool) async throws {
        guard !capturedSnapshot else { return }
        if isSnapshot {
            capturedSnapshot = true
            try await store.setRaadsScore(Self.lateScore, for: 2, user: 50)
        } else if ordinaryEdits < Self.editLimit {
            ordinaryEdits += 1
            try await store.setRaadsScore(ordinaryEdits + 1, for: 2, user: 50)
        }
    }
}
