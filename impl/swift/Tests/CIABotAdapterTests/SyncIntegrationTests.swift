import CIABotCore
import DiscordBM
import Foundation
import Testing
@testable import CIABot

/// Two independent clients see the same ordered private channel. Discord accepts the
/// first upload but the sender never sees the response.
private actor SharedChannel {
    private(set) var posts = [(author: Int, file: Data, content: String)]()
    private(set) var reactions = [Int]()
    private(set) var downloads = [Int]()
    var head: UInt64 { 100 + UInt64(posts.count) }

    var deliveredBothDeltas: Bool {
        ["count", "record"].allSatisfy { type in
            posts.contains { $0.file.range(of: Data(#""type":"\#(type)""#.utf8)) != nil }
        }
    }

    func respond(_ call: RecordingDiscordClient.Call, bot: Int) throws -> RecordingDiscordClient.Reply {
        let body: String
        switch call.request.endpoint {
        case .api(.getChannel(let id)) where id.rawValue == "50":
            body = #"{"id":"50","guild_id":"2","type":0}"#
        case .api(.getChannel):
            let bits = StringBitField<Permission>([.viewChannel, .sendMessages, .readMessageHistory, .attachFiles])
            body = SyncChannelTests.channel(denyEveryone: true, grant: UInt64(bits.rawValue))
                .replacingOccurrences(of: #""id":"3""#, with: #""id":"\#(bot)""#)
        case .api(.getGuild):
            let bits = StringBitField<Permission>([.viewChannel, .sendMessages, .addReactions])
            body = SyncChannelTests.guild.replacingOccurrences(of: #""1024""#, with: "\"\(bits.rawValue)\"")
        case .api(.getGuildMember):
            body = SyncChannelTests.member.replacingOccurrences(of: #""id":"3""#, with: #""id":"\#(bot)""#)
        case .api(.listGuildChannels), .api(.listGuildRoles), .api(.listGuildStickers): body = "[]"
        case .api(.addMessageReaction):
            reactions.append(bot)
            return .init(204)
        case .api(.listMessages):
            let after = call.request.queries.first { $0.0 == "after" }?.1.flatMap(Int.init)
            let ids = (100...Int(head)).reversed().filter { $0 > (after ?? (Int(head) - 1)) }
            let page = ids.map { id in
                guard id > 100 else { return historyMessage(id) }
                let post = posts[id - 101]
                return historyMessage(id, author: post.author, content: post.content)
            }
            body = "[" + page.joined(separator: ",") + "]"
        case .api(.createMessage):
            let file = try #require(call.files.first)
            try #require(call.files.count == 1 && file.filename == "sync.json")
            let payload = try call.json(as: [String: Any].self)
            let content = try #require(payload["content"] as? String)
            posts.append((bot, Data(file.data.readableBytesView), content))
            if posts.count == 1 { return .lostResponse }
            body = historyMessage(Int(head), author: bot, content: content)
        default:
            Issue.record("Unexpected endpoint \(call.request.endpoint)")
            return .init(404)
        }
        return .init(200, json: body)
    }

    func download(_ address: String, limit: Int) async throws -> Data {
        let id = try #require(address.split(separator: "/").last.flatMap { Int($0) })
        downloads.append(id)
        try #require(id > 100 && id <= Int(head), "A first start must skip history through the original head")
        let data = posts[id - 101].file
        try #require(data.count <= limit)
        return data
    }
}

private struct Replica {
    let store: GuildStore
    let sync: DiscordSync
    let gateway: GatewayEvents

    static func open(_ id: Int, peer: Int, file: URL, channel: SharedChannel, now: Date, seed: Bool) async throws -> Self {
        let settings = try StartupSettings(environment: [
            "DISCORD_TOKEN": "dummy", "CIABOT_DB": file.path, "CIABOT_SYNC_CHANNEL": "1",
            "CIABOT_SYNC_PEERS": String(peer), "CIABOT_SYNC_MODE": "state"
        ])
        let store = try await GuildStore.open(settings: settings)
        if seed {
            try await store.observe(2)
            try await store.updateSettings(for: 2) { settings in
                settings.randomChance = 0
                settings.dossiersEnabled = true
            }
            try await store.enlist(for: 2, user: 8, at: now - 60) { _ in true }
            if id == 9 {
                try await store.setRaadsScore(55, for: 2, user: 99)
                try await store.enlist(for: 2, user: 99, at: now - 60) { _ in true }
                _ = try await store.recordMatch("js", for: 2, originalAuthorID: 99, at: now - 60)
            }
        }
        let client = RecordingDiscordClient { try await channel.respond($0, bot: id) }
        let bot = UInt64(id)
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: bot, download: channel.download,
                               now: { now }, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store,
                                       syncPush: { try await sync.push(guild: $0, interactionCreatedAt: $1) })
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: bot,
                                                   diagnostic: { Issue.record("\($0)") })
        let gateway = GatewayEvents(client: client, botID: bot, store: store, commands: commands, sync: sync,
                                    state: settings.syncState, diagnostic: { Issue.record("\($0)") }) {
            await pipeline.handle($0, settings: $1, eligibility: $2)
        }
        try #require(await sync.ready() == 2)
        let presence = #"""
            {"user":{"id":"\#(peer)","username":"peer","discriminator":"0","bot":true},
             "guild_id":"2","status":"online","client_status":{},"activities":[]}
            """#
        try await gateway.handle(.presenceUpdate(JSONDecoder().decode(Gateway.PresenceUpdate.self, from: Data(presence.utf8))))
        return Self(store: store, sync: sync, gateway: gateway)
    }

    func close() async throws {
        await sync.shutdown()
        try await store.close()
    }

    func catchUp(to head: UInt64) async throws {
        let deadline = ContinuousClock.now + .seconds(8)
        repeat {
            if let cursor = try await store.syncCursor(guild: 2, channel: 1), cursor >= head { return }
            await sync.notify()
            try await Task.sleep(for: .milliseconds(10))
        } while ContinuousClock.now < deadline
        Issue.record("Did not catch up through \(head)")
    }
}

@Suite struct SyncIntegrationTests {
    @Test("Two online bots elect once, recover a lost response, and converge through a peer restart and push")
    func twoReplicas() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: directory) }
        let channel = SharedChannel()
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let firstFile = directory.appendingPathComponent("first.sqlite")
        let secondFile = directory.appendingPathComponent("second.sqlite")
        let first = try await Replica.open(3, peer: 9, file: firstFile, channel: channel, now: now, seed: true)
        let second = try await Replica.open(9, peer: 3, file: secondFile, channel: channel, now: now, seed: true)
        let start = SyncRoleProtocol.firstID(at: now)
        let message = try #require((start...(start + 100)).first {
            SyncElection.winner(message: $0, bot: 3, act: true, onlinePeers: [9]) == 3
        })
        #expect(SyncElection.winner(message: message, bot: 9, act: true, onlinePeers: [3]) == 3)
        let raw = #"""
            {"id":"\#(message)","guild_id":"2","channel_id":"50","type":0,"content":"js",
             "author":{"id":"8","username":"person","discriminator":"0"},"member":{"roles":[]},
             "timestamp":"2027-01-15T08:00:00.000000+00:00","tts":false,"mention_everyone":false,
             "mention_roles":[],"mentions":[],"attachments":[],"embeds":[],"pinned":false}
            """#
        let event = try JSONDecoder().decode(Gateway.MessageCreate.self, from: Data(raw.utf8))
        try await first.gateway.handle(.messageCreate(event))
        try await second.gateway.handle(.messageCreate(event))
        let effects = await channel.reactions
        #expect(effects == [3, 3, 3])
        #expect(try await second.store.dossier(for: 2, user: 8, now: now)?.days.isEmpty == true)

        let deadline = ContinuousClock.now + .seconds(8)
        while await !channel.deliveredBothDeltas, ContinuousClock.now < deadline {
            await first.sync.notify()
            try await Task.sleep(for: .milliseconds(10))
        }
        let posts = await channel.posts
        try #require(await channel.deliveredBothDeltas)
        try await first.catchUp(to: channel.head)
        try await second.catchUp(to: channel.head)
        for type in ["count", "record"] {
            #expect(posts.filter { $0.file.range(of: Data(#""type":"\#(type)""#.utf8)) != nil }.count == 1)
        }
        for replica in [first, second] {
            let standings = try await replica.store.leaderboard("js", for: 2)
            #expect(standings.entries.first(where: { $0.userID == 8 })?.count == 1)
            #expect(try await replica.store.dossier(for: 2, user: 8, now: now)?.days.values.first?.messages == 1)
        }
        try await second.close()

        try await first.store.updateSettings(for: 2) { $0.bypassPrefix = "!!"; $0.pausedForever = true }
        try await first.store.resetTally("js", for: 2)
        try await first.store.forget(for: 2, user: 8)
        try await first.store.enlist(for: 2, user: 7, at: now) { _ in true }
        try await first.store.setRaadsScore(0, for: 2, user: 7)
        #expect(try await first.sync.push(guild: 2))
        let restarted = try await Replica.open(9, peer: 3, file: secondFile, channel: channel, now: now, seed: false)
        try await restarted.catchUp(to: channel.head)
        let expected = try await SettingsFile.exportWithData(store: first.store, guild: 2, includeDossiers: true, now: now)
        let actual = try await SettingsFile.exportWithData(store: restarted.store, guild: 2, includeDossiers: true, now: now)
        #expect(expected.settings == actual.settings)
        #expect(expected.data == actual.data)
        #expect(try await restarted.store.enlistedCount(for: 2) == 1)
        #expect(try await restarted.store.raadsScore(for: 2, user: 99) == nil)
        #expect(try await restarted.store.raadsScore(for: 2, user: 7) == 0)
        #expect(try await restarted.store.leaderboard("js", for: 2).entries.isEmpty)
        #expect(try await restarted.store.settings(for: 2).pausedForever)
        #expect(await channel.posts.allSatisfy { $0.author == 3 })
        #expect(await channel.downloads.contains(100) == false)
        #expect(try await restarted.store.nextSyncBatch(guild: 2, now: now) == nil)
        try await restarted.close()
        try await first.close()
    }
}
