import CIABotCore
import DiscordBM
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import Testing

@testable import CIABot

/// A Discord message returned by REST. The attachment URL encodes the test's message ID.
func historyMessage(_ id: Int, author: Int = 9, bot: Bool = true, filename: String = "sync.json",
                    size: Int = 100, webhook: Bool = false, content: String = "") -> String {
    let hook = webhook ? #","webhook_id":"42""# : ""
    return #"""
    {"id":"\#(id)","channel_id":"1","type":0,"author":{"id":"\#(author)","username":"actor","bot":\#(bot),"discriminator":"0"},
     "content":"\#(content)","timestamp":"2026-10-01T00:00:00.000000+00:00","tts":false,"mention_everyone":false,"mentions":[],
     "mention_roles":[],"pinned":false,"embeds":[],"attachments":[{"id":"99","filename":"\#(filename)","size":\#(size),
     "url":"https://cdn.discordapp.com/attachments/1/\#(id)","proxy_url":"dummy"}]\#(hook)}
    """#
}

final class MissingSyncAttachment: URLProtocol {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        guard let url = request.url, let code = Int(url.lastPathComponent),
              let response = HTTPURLResponse(url: url, statusCode: code, httpVersion: nil, headerFields: nil) else {
            client?.urlProtocol(self, didFailWithError: URLError(.badServerResponse))
            return
        }
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocolDidFinishLoading(self)
    }

    override func stopLoading() {}
}

#if !canImport(FoundationNetworking)
extension MissingSyncAttachment: @unchecked Sendable {}
#endif

@Suite struct SyncHistoryTests {
    private actor Downloads {
        var attempted: [Int] = []

        func fetch(_ url: String, maxBytes: Int) async throws -> Data {
            #expect(maxBytes == 8 << 20)
            let id = try #require(url.split(separator: "/").last.flatMap { Int($0) })
            attempted.append(id)
            if id == 105 && attempted.filter({ $0 == 105 }).count == 1 { throw URLError(.timedOut) }
            if id == 6 { return Data("malformed".utf8) }
            if id == 7 { throw AttachmentDownload.Invalid.size }
            return Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":\#(id)}]}"#.utf8)
        }
    }

    @Test func durableHistoryRetriesAtGapAndReadsNextPageInOrder() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy",
            "CIABOT_DB": dir.appendingPathComponent("state.db").path, "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let state = try #require(settings.syncState)
        let downloads = Downloads()
        let client = RecordingDiscordClient { call in
            let cursor = call.request.queries.first { $0.0 == "after" }?.1
            let page: [String]
            switch cursor {
            case nil:
                // Initial history includes this older trusted post. Its attachment must never be fetched.
                page = [historyMessage(5)]
            case "5":
                page = (6...105).reversed().map { id in
                    switch id {
                    case 6, 7, 104, 105: historyMessage(id)
                    case 8: historyMessage(id, author: 99)
                    case 9: historyMessage(id, bot: false)
                    case 10: historyMessage(id, webhook: true)
                    case 11: historyMessage(id, size: (8 << 20) + 1)
                    default: historyMessage(id, filename: "roles.json")
                    }
                }
            case "104":
                // A live post arrived after the first page and while the worker was offline.
                page = [historyMessage(106, author: 3), historyMessage(105)]
            case "106": page = []
            default:
                Issue.record("Unexpected history cursor \(String(describing: cursor))")
                page = []
            }
            return .init(200, json: "[" + page.joined(separator: ",") + "]")
        }
        func history(_ store: GuildStore) -> SyncHistory {
            SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3, download: downloads.fetch,
                        now: Date.init, diagnostic: { Issue.record("\($0)") })
        }
        let first = try await GuildStore.open(settings: settings)
        try await history(first).start()
        #expect(try await first.syncCursor(guild: 2, channel: 1) == 5)
        await #expect(throws: URLError.self) { try await history(first).read() }
        #expect(try await first.syncCursor(guild: 2, channel: 1) == 104)
        #expect(try await first.raadsScore(for: 2, user: 11) == 104)
        try await first.close()

        let second = try await GuildStore.open(settings: settings)
        let resumed = history(second)
        try await resumed.start()
        #expect(try await resumed.read() == 106)
        #expect(try await resumed.read() == 106)
        #expect(try await second.raadsScore(for: 2, user: 11) == 106)
        #expect(try await second.nextSyncBatch(guild: 2, now: Date()) == nil)
        #expect(await downloads.attempted == [6, 7, 104, 105, 105, 106])
        try await second.close()
    }
}

extension SyncHistoryTests {
    @Test("Unrelated Discord payloads do not block the initial cursor, receipt scans or replay")
    func ignoresUnrelatedMessageDetails() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let nonce = SyncUpload.makeNonce()
        let forwarded = historyMessage(100, author: 7, bot: false).dropLast()
            + #","message_snapshots":[{"message":{"type":0,"content":"forwarded","attachments":[]}}]}"#
        let components = historyMessage(101, author: 7).dropLast()
            + #","components":[{"type":10,"content":"text"}]}"#
        let receipt = historyMessage(102, author: 3, content: "CIABot sync \(nonce)")
        let page = "[\(receipt),\(components)]"
        let client = RecordingDiscordClient([.init(json: "[\(forwarded)]"), .init(json: page), .init(json: page)])
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { address, _ in
                                      #expect(address.hasSuffix("/102"))
                                      return Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
                                  }, now: Date.init, diagnostic: { Issue.record("\($0)") })
        try await history.start()
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        #expect(try await history.findPost(nonce: nonce, after: 100) { _ in } == 102)
        #expect(try await history.read() == 102)
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        try await store.close()
    }

    @Test("A later message cannot confirm a deleted or stripped snapshot", arguments: [true, false])
    func missingReceipt(deleted: Bool) async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let post = deleted ? historyMessage(102, author: 99) : historyMessage(101, author: 3, filename: "roles.json")
        let client = RecordingDiscordClient([.init(json: "[]"), .init(json: "[\(post)]")])
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in Issue.record("Unexpected download"); return Data() },
                                  now: Date.init, diagnostic: { _ in })
        try await history.start()
        await #expect(throws: TransferError.self) { try await history.read(requiring: 101) }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == (deleted ? 102 : 101))
        try await store.close()
    }

    @Test(arguments: [404, 410])
    func logsAndAdvancesPastMissingAttachment(status: Int) async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let client = RecordingDiscordClient([
            .init(json: "[]"), .init(json: "[\(historyMessage(status + 1)),\(historyMessage(status))]"), .init(json: "[]")
        ])
        let data = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"11","score":90}]}"#.utf8)
        let (diagnostics, report) = AsyncStream<String>.makeStream()
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { address, maxBytes in
                                      if address.hasSuffix("/\(status + 1)") { return data }
                                      let configuration = URLSessionConfiguration.ephemeral
                                      configuration.protocolClasses = [MissingSyncAttachment.self]
                                      return try await AttachmentDownload.read(address, maxBytes: maxBytes, configuration: configuration)
                                  }, now: Date.init, diagnostic: { report.yield($0) })
        try await history.start()
        #expect(try await history.read() == UInt64(status + 1))
        #expect(try await history.read() == UInt64(status + 1))
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        report.finish()
        var messages: [String] = []
        for await message in diagnostics { messages.append(message) }
        #expect(messages == ["Sync skipped missing attachment in message \(status)."])
        try await store.close()
    }

    @Test func recognizesSelfPostsBeforeDownloadingAnyAttachmentOnThePage() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let nonce = SyncUpload.makeNonce()
        let content = "CIABot sync \(nonce)"
        let page = [historyMessage(1, content: content), historyMessage(2, author: 3, webhook: true, content: content),
                    historyMessage(3, author: 3, content: "CIABot sync malformed!"), historyMessage(4, author: 3, content: content)]
        let client = RecordingDiscordClient([.init(json: "[]"), .init(json: "[\(page.reversed().joined(separator: ","))]")])
        let (matches, report) = AsyncStream<UInt64>.makeStream()
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { address, _ in
                                      #expect(address.hasSuffix("/1"))
                                      throw URLError(.timedOut)
                                  }, now: Date.init, diagnostic: { Issue.record("\($0)") })
        try await history.start()
        await #expect(throws: URLError.self) {
            try await history.read { id, observed in
                #expect(observed == nonce)
                report.yield(id)
            }
        }
        report.finish()
        var ids: [UInt64] = []
        for await id in matches { ids.append(id) }
        #expect(ids == [4])
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 0)
        try await store.close()
    }

    @Test func findsAcceptedPostAcrossHistoryPagesWithoutApplyingEvents() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let nonce = SyncUpload.makeNonce()
        let content = "CIABot sync \(nonce)"
        let client = RecordingDiscordClient { call in
            let page: [String]
            switch call.request.queries.first(where: { $0.0 == "after" })?.1 {
            case nil: page = []
            case "0": page = (1...100).reversed().map { historyMessage($0, content: content) }
            case "100": page = [historyMessage(102, author: 3, content: content), historyMessage(101)]
            default: Issue.record("Unexpected metadata search cursor"); page = []
            }
            return .init(json: "[\(page.joined(separator: ","))]")
        }
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in
                                      Issue.record("A metadata search should not download attachments")
                                      throw URLError(.unsupportedURL)
                                  }, now: Date.init, diagnostic: { Issue.record("\($0)") })
        try await history.start()
        let (pages, checkpoint) = AsyncStream<UInt64>.makeStream()
        #expect(try await history.findPost(nonce: nonce, after: 0) { checkpoint.yield($0) } == 102)
        checkpoint.finish()
        var positions: [UInt64] = []
        for await position in pages { positions.append(position) }
        #expect(positions == [100])
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 0)
        try await store.close()
    }

    @Test func refusesOnlySettingsEventsThatNeedAnInaccessibleChannel() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let client = RecordingDiscordClient([
            .init(json: "[]"),
            .init(json: "[\(historyMessage(1))]"),
            .init(json: "[]"), .init(json: "[]"), .init(json: "[]"),
            .init(403, json: #"{"code":50001,"message":"Missing Access"}"#),
            .init(404, json: #"{"code":10003,"message":"Unknown Channel"}"#),
            .init(json: #"{"id":"83","type":12,"guild_id":"2"}"#),
            .init(json: #"{"id":"85","type":12,"guild_id":"2"}"#),
            .init(json: "[]")
        ])
        let data = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"raads","user":"11","score":120},
                {"type":"settings","file":"format=1\nchannel_mode='allow'\nchannels=[81]\nenabled=false"},
                {"type":"state","settings":"format=1\ndossier_channels=[81]","data":{"ciabot_data":1}},
                {"type":"settings","file":"format=1\nchannel_mode='allow'\nchannels=[82,83]\nbase_chance=0"},
                {"type":"settings","file":"format=1\nchannel_mode='allow'\nchannels=[84]\nbase_chance=-1"},
                {"type":"settings","file":"format=1\nchannels=[85,82]\nmax_chance=0"}
            ]}
            """#.utf8)
        let (diagnostics, report) = AsyncStream<String>.makeStream()
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in data }, now: Date.init, diagnostic: { report.yield($0) })
        try await history.start()
        #expect(try await history.read() == 1)
        #expect(try await history.read() == 1)
        report.finish()
        var messages: [String] = []
        for await message in diagnostics { messages.append(message) }
        #expect(messages == [1, 2, 4].map { "Sync skipped invalid event \($0) in message 1." })
        let applied = try await store.settings(for: 2)
        #expect(applied.enabled)
        #expect(applied.channelMode == .allow && applied.channels == [85])
        #expect(applied.baseChance == 0 && applied.maxChance == 0)
        #expect(try await store.raadsScore(for: 2, user: 11) == 120)
        #expect(await client.calls.compactMap {
            if case .api(.getChannel(let id)) = $0.request.endpoint { return id.rawValue }
            return nil
        } == ["81", "82", "83", "85"])
        try await store.close()
    }

    @Test func independentlyInvalidSettingsAndStateSkipInventory() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let client = RecordingDiscordClient([.init(json: "[]"), .init(json: "[\(historyMessage(1))]")])
        let data = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"settings","file":"format=2\nchannel_mode='allow'\nchannels=[81]\ndossier_channels=[82]"},
                {"type":"state","settings":"format=1\ndossier_channels=[83]\nexclusions=[{role=2}]","data":{"ciabot_data":1}},
                {"type":"raads","user":"11","score":90}
            ]}
            """#.utf8)
        let (diagnostics, report) = AsyncStream<String>.makeStream()
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in data }, now: Date.init, diagnostic: { report.yield($0) })
        try await history.start()
        #expect(try await history.read() == 1)
        #expect(await client.calls.count == 2)
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        let settings = try await store.settings(for: 2)
        #expect(settings.channels.isEmpty && settings.dossierChannels.isEmpty)

        report.finish()
        var messages: [String] = []
        for await message in diagnostics { messages.append(message) }
        #expect(messages == [0, 1].map { "Sync skipped invalid event \($0) in message 1." })
        try await store.close()
    }

    @Test func permanentGuildInventoryFailureSkipsSettingsWithoutBlockingActivity() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let client = RecordingDiscordClient([
            .init(json: "[]"), .init(json: "[\(historyMessage(1))]"), .init(403),
            .init(json: "[]")
        ])
        let data = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"settings","file":"format=1\nenabled=false"},
                {"type":"raads","user":"11","score":90}
            ]}
            """#.utf8)
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in data }, now: Date.init,
                                  diagnostic: { #expect($0 == "Sync skipped invalid event 0 in message 1.") })
        try await history.start()
        #expect(try await history.read() == 1)
        #expect(try await history.read() == 1)
        #expect(try await store.settings(for: 2).enabled)
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        try await store.close()
    }

    @Test(arguments: [429, 503])
    func transientChannelFailureRetriesTheWholePost(status: Int) async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let page: RecordingDiscordClient.Reply = .init(json: "[\(historyMessage(1))]")
        let listings: [RecordingDiscordClient.Reply] = Array(repeating: .init(json: "[]"), count: 3)
        let thread: RecordingDiscordClient.Reply = .init(json: #"{"id":"81","type":12,"guild_id":"2"}"#)
        let client = RecordingDiscordClient([.init(json: "[]"), page] + listings + [.init(status), page] + listings + [thread])
        let data = Data(#"""
            {"ciabot_sync":1,"server":"2","events":[
                {"type":"raads","user":"11","score":90},
                {"type":"settings","file":"format=1\nchannel_mode='allow'\nchannels=[81]"}
            ]}
            """#.utf8)
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: { _, _ in data }, now: Date.init, diagnostic: { Issue.record("\($0)") })
        try await history.start()
        await #expect(throws: (any Error).self) { try await history.read() }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 0)
        #expect(try await store.raadsScore(for: 2, user: 11) == nil)
        #expect(try await history.read() == 1)
        let applied = try await store.settings(for: 2)
        #expect(applied.channelMode == .allow && applied.channels == [81])
        #expect(try await store.raadsScore(for: 2, user: 11) == 90)
        try await store.close()
    }

    @Test func paginatesAfterAnEmptyBaseline() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
                                                       "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let state = try #require(config.syncState)
        let client = RecordingDiscordClient { call in
            let cursor = call.request.queries.first { $0.0 == "after" }?.1
            let ids: [Int]
            switch cursor {
            case nil: ids = []
            case "0": ids = Array((1...100).reversed())
            case "100": ids = Array((101...200).reversed())
            case "200": ids = [201]
            default: Issue.record("Unexpected cursor"); ids = []
            }
            let page = ids.map { historyMessage($0, filename: $0.isMultiple(of: 100) || $0 == 201 ? "sync.json" : "roles.json") }
            return .init(200, json: "[" + page.joined(separator: ",") + "]")
        }
        let downloads = Downloads()
        let history = SyncHistory(client: client, store: store, settings: state, guild: 2, bot: 3,
                                  download: downloads.fetch, now: Date.init, diagnostic: { Issue.record("\($0)") })
        try await history.start()
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 0)
        try await history.start()
        #expect(try await history.read() == 201)
        #expect(await downloads.attempted == [100, 200, 201])
        #expect(await client.calls.count == 4)
        #expect(try await store.raadsScore(for: 2, user: 11) == 201)
        try await store.close()
    }
}
