import CIABotCore
import DiscordBM
import Foundation
import Logging
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import Testing

@testable import CIABot

/// Small REST channel with an independent attachment store. An accepted POST is visible
/// to the next 'after' request, including when its response is lost.
actor TestSyncChannel {
    let publicChannel: Bool
    private let peerPost: Int?
    private var loseFirstUpload: Bool
    private(set) var uploads: [Data] = []
    private(set) var reads = 0
    private var files: [Int: Data] = [:]

    init(publicChannel: Bool = false, loseFirstUpload: Bool = false, peerPost: (id: Int, data: Data)? = nil) {
        self.publicChannel = publicChannel
        self.loseFirstUpload = loseFirstUpload
        self.peerPost = peerPost?.id
        if let peerPost { files[peerPost.id] = peerPost.data }
    }

    func respond(_ call: RecordingDiscordClient.Call) async throws -> RecordingDiscordClient.Reply {
        let json: String
        switch call.request.endpoint {
        case .api(.getChannel(let id)):
            guard id.rawValue == "1" else { return .init(403) }
            let grant = StringBitField<Permission>([.viewChannel, .sendMessages, .attachFiles, .readMessageHistory])
            json = SyncChannelTests.channel(denyEveryone: !publicChannel, grant: UInt64(grant.rawValue))
        case .api(.getGuild): json = SyncChannelTests.guild
        case .api(.getGuildMember): json = SyncChannelTests.member
        case .api(.listGuildChannels), .api(.listGuildRoles), .api(.listGuildStickers): json = "[]"
        case .api(.listMessages):
            let after = call.request.queries.first { $0.0 == "after" }?.1.flatMap(Int.init)
            let ids = files.keys.sorted()
            let page = after.map { start in Array(ids.filter { $0 > start }.prefix(100).reversed()) } ?? Array(ids.suffix(1))
            json = "[" + page.map { historyMessage($0, author: $0 == peerPost ? 9 : 3) }.joined(separator: ",") + "]"
        case .api(.createMessage):
            let id = (files.keys.max() ?? 100) + 1
            #expect(call.files.count == 1)
            let file = try #require(call.files.first)
            #expect(file.filename == "sync.json")
            let mentions = try #require(try call.json(as: [String: Any].self)["allowed_mentions"] as? [String: Any])
            #expect(mentions["parse"] as? [String] == [])
            let data = Data(file.data.readableBytesView)
            files[id] = data
            uploads.append(data)
            if loseFirstUpload {
                loseFirstUpload = false
                return .lostResponse
            }
            json = historyMessage(id, author: 3)
        default:
            Issue.record("Unexpected REST endpoint \(call.request.endpoint)")
            return .init(404)
        }
        return .init(200, json: json)
    }

    func download(_ address: String, limit: Int) async throws -> Data {
        let id = try #require(address.split(separator: "/").last.flatMap { Int($0) })
        let data = try #require(files[id])
        #expect(data.count <= limit)
        reads += 1
        return data
    }
}

@Suite struct DiscordSyncTests {
    @Test func flushesLocalChangesAfterARefusedPeerEvent() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": "false"])
        let store = try await GuildStore.open(settings: settings)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 99)
        try await store.setRaadsScore(12, for: 2, user: 50)
        let data = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"settings","file":"format=1\nchannel_mode='allow'\nchannels=[81]"},
                {"type":"raads","user":"51","score":34}
            ]}
            """#.utf8)
        let channel = TestSyncChannel(peerPost: (100, data))
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3, download: channel.download,
                               diagnostic: { #expect($0 == "Sync skipped invalid event 0 in message 100.") })
        #expect(await sync.ready() == 2)
        let deadline = ContinuousClock.now + .seconds(5)
        while try await store.syncCursor(guild: 2, channel: 1) != 101, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 101)
        #expect(try await store.raadsScore(for: 2, user: 51) == 34)
        let expected = Data(#"{"ciabot_sync":1,"events":[{"score":12,"type":"raads","user":"50"}],"server":"2"}"#.utf8)
        #expect(await channel.uploads == [expected])
        #expect(try await store.nextSyncBatch(guild: 2, now: Date()) == nil)
        await sync.shutdown()
        try await store.close()
    }

    @Test func retryKeepsBatchAndLaterChangesBeforePassivePush() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": "false"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel(loseFirstUpload: true)
        let client = RecordingDiscordClient(responder: channel.respond)
        let (ticks, clock) = AsyncStream<Void>.makeStream()
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3, download: channel.download,
                               sleep: {
                                   for await _ in ticks { return }
                                   throw CancellationError()
                               }, diagnostic: { _ in })
        #expect(try await sync.push(guild: 2) == false)
        #expect(await sync.ready() == 2)
        #expect(try await sync.push(guild: 22) == false)
        try await store.setRaadsScore(0, for: 2, user: 50)
        await sync.notify()
        let deadline = ContinuousClock.now + .seconds(8)
        while await channel.uploads.isEmpty, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        try await store.setRaadsScore(200, for: 2, user: 50)
        clock.yield(())
        while await channel.uploads.count < 3, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        #expect(await channel.uploads.count == 3)
        #expect(try await sync.push(guild: 2))
        clock.finish()
        let uploads = await channel.uploads
        try #require(uploads.count == 4)
        #expect(uploads[0] == uploads[1])
        let expected = Data(#"{"ciabot_sync":1,"events":[{"score":0,"type":"raads","user":"50"}],"server":"2"}"#.utf8)
        #expect(uploads[0] == expected)
        #expect(try await store.raadsScore(for: 2, user: 50) == 200)
        #expect(await channel.reads == 4)
        let events = try uploads.map {
            let json = try #require(try JSONSerialization.jsonObject(with: $0) as? [String: Any])
            return try #require((json["events"] as? [[String: Any]])?.first)
        }
        #expect(events[2]["score"] as? Int == 200)
        #expect(events[3]["type"] as? String == "state")
        #expect(try await store.nextSyncBatch(guild: 2, now: Date()) == nil)
        await sync.shutdown()
        #expect(try await sync.push(guild: 2) == false)
        try await store.close()
    }
}

extension SyncGatewayTests {
    @Test func disallowedIntentsInterruptsAnOpenEventStream() async throws {
        let (refusals, signal) = AsyncStream<UInt>.makeStream()
        var logger = Logger(label: "GatewayManager") { _ in GatewayCloseMonitor { signal.yield($0) } }
        logger[metadataKey: "gateway-id"] = "42"
        let message: Logger.Message = "Received connection close notification. Will try to reconnect"
        logger.warning(message, metadata: ["code": "authenticationFailed"])
        logger.warning(message, metadata: ["code": "invalidIntents"])
        logger.warning(message, metadata: ["code": "disallowedIntents"])
        signal.finish()
        var closeIDs: [UInt] = []
        for await id in refusals { closeIDs.append(id) }
        #expect(closeIDs == [42])

        let (codes, close) = AsyncStream<UInt>.makeStream()
        let (events, connected) = AsyncStream<Void>.makeStream()
        let task = Task {
            try await GatewayCloseMonitor.run(manager: 42, refusals: codes) {
                for await _ in events {}
            }
        }
        close.yield(41)
        close.yield(42)
        #expect(try await task.value)
        connected.finish()
        close.finish()
        #expect(SyncPresence.intents(requestPresence: true).contains(.guildPresences))
        #expect(!SyncPresence.intents(requestPresence: false).contains(.guildPresences))
    }
}

private final class OversizedRoleResponse: URLProtocol {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        guard let url = request.url, let response = HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil,
                                                                    headerFields: ["Content-Length": "8"]) else { return }
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(repeating: 0, count: 1_020))
        client?.urlProtocol(self, didLoad: Data(repeating: 0, count: 5))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

#if !canImport(FoundationNetworking)
// Darwin URLProtocol is Sendable. The stub adds no mutable state.
extension OversizedRoleResponse: @unchecked Sendable {}
#endif

extension DiscordSyncTests {
    @Test func enforcesRoleBudgetOnActualBytes() async throws {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [OversizedRoleResponse.self]
        await #expect(throws: AttachmentDownload.Invalid.size) {
            try await AttachmentDownload.read("https://cdn.discordapp.com/attachments/1/test.json",
                                              maxBytes: SyncRoleProtocol.maxBytes, configuration: configuration)
        }
    }
}

extension DiscordSyncTests {
    @Test func anEditDuringSnapshotUploadSurvivesTheSendersCopy() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": "false"])
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.setRaadsScore(33, for: 2, user: 50)
        let channel = TestSyncChannel()
        let (captured, signal) = AsyncStream<Void>.makeStream()
        let (resumed, resume) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            if let file = call.files.first {
                let json = try #require(try JSONSerialization.jsonObject(with: Data(file.data.readableBytesView)) as? [String: Any])
                if (json["events"] as? [[String: Any]])?.first?["type"] as? String == "state" {
                    signal.finish()
                    for await _ in resumed {}
                }
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        let pushed = Task { try await sync.push(guild: 2) }
        let watchdog = Task {
            do { try await Task.sleep(for: .seconds(6)) } catch { return }
            Issue.record("The snapshot upload did not reach Discord")
            signal.finish()
            resume.finish()
        }
        for await _ in captured {}
        try await store.setRaadsScore(44, for: 2, user: 50)
        resume.finish()
        #expect(try await pushed.value)
        watchdog.cancel()
        #expect(try await store.raadsScore(for: 2, user: 50) == 44)
        await sync.notify()
        let deadline = ContinuousClock.now + .seconds(5)
        while await channel.reads < 2, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        #expect(await channel.uploads.count == 2)
        #expect(try await store.raadsScore(for: 2, user: 50) == 44)
        await sync.shutdown()
        try await store.close()
    }
}
