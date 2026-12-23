import Foundation
import Testing
import TOMLDecoder
@testable import CIABotCore

@Suite struct SyncFixtures {
    struct Row: Decodable, Sendable, CustomTestStringConvertible {
        struct Message: Decodable, Sendable {
            let id, author: String
            let file: ActivityFixtureValue?
            let text: String?
        }

        struct Server: Decodable, Sendable {
            let pause: ActivityFixtureValue?
            let tallies: [String: ActivityFixtureValue]
            let dossiers: [ActivityFixtureValue]?
            let raads: [String: Int]?
            let counted: [[String]]?
            let recorded: [String]?
            let settings: [String: ActivityFixtureValue]?

            func dataFile() throws -> ActivityDataFile {
                let file = ActivityFixtureValue.object([
                    "ciabot_data": .integer(1), "pause": pause ?? .null,
                    "tallies": .array(tallies.map { .object(["name": .text($0.key), "counts": $0.value]) }),
                    "dossiers": .array(dossiers ?? []),
                    "raads": .array((raads ?? [:]).map { .object(["user": .text($0.key), "score": .integer(Int64($0.value))]) }),
                ])
                return try ActivityDataFile.decode(JSONEncoder().encode(file))
            }
        }

        let name, bot: String, peers: [String], now: Double
        let before, want: Server
        let messages: [Message]
        var testDescription: String { name }
        enum CodingKeys: String, CodingKey { case name, bot = "self", peers, now, before, want, messages }
    }

    @Test(arguments: try SharedFixtures.cases("sync.json", as: Row.self))
    func replicatedState(_ row: Row) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await verify(row, on: StoreContract { try await GuildStore.open(settings: db.settings) })
    }

    func verify(_ row: Row, on db: StoreContract) async throws {
        let guild: UInt64 = 1, channel: UInt64 = 2
        let now = Date(timeIntervalSince1970: row.now)
        let bot = try #require(UInt64(row.bot)), peers = try Set(row.peers.map { try #require(UInt64($0)) })
        let definitions = try TallyDefinitions(row.before.tallies.keys.sorted().map {
            try TallyDefinition(name: $0, words: [MatchTerm(text: $0)], reaction: "👀")
        })
        try await db.withStore { store in
            try await store.observe(guild)
            try await store.editConfiguration(for: guild, apply: true) { _, list in list = definitions }
            _ = try await store.importActivity(row.before.dataFile(), for: guild, now: now, apply: true)
            try await store.transaction {
                for pair in row.before.counted ?? [] {
                    try #require(pair.count == 2)
                    _ = try await store.rememberSyncSource(guild: guild, tally: pair[0], message: #require(UInt64(pair[1])))
                }
                for source in row.before.recorded ?? [] {
                    _ = try await store.rememberSyncSource(guild: guild, tally: nil, message: #require(UInt64(source)))
                }
            }
            _ = try await store.startSync(guild: guild, channel: channel, startingAfter: 0)
            for post in row.messages {
                let author = try #require(UInt64(post.author)), id = try #require(UInt64(post.id))
                guard SyncEnvelope.accepts(author: author, bot: bot, peers: peers, isBot: true, webhook: false) else { continue }
                let bytes = try post.text.map { Data($0.utf8) } ?? JSONEncoder().encode(#require(post.file))
                guard let envelope = SyncEnvelope.decode(bytes, guild: guild) else { continue }
                _ = try await store.applySync(envelope, guild: guild, channel: channel, message: id, now: now, isSelf: author == bot)
            }
            let snapshot = try await store.activitySnapshot(for: guild, includeDossiers: true, now: now)
            let want = try row.want.dataFile()
            #expect(snapshot.data.pause == want.pause)
            #expect(snapshot.data.tallies == want.tallies)
            #expect(snapshot.data.dossiers == want.dossiers)
            #expect(snapshot.data.raads == want.raads)
            if let settings = row.want.settings {
                let document = try SettingsFile.parse(SettingsFile.encode(snapshot.settings, snapshot.tallies))
                let fields = try Dictionary<String, Any>(document)
                let expected = try #require(JSONSerialization.jsonObject(with: JSONEncoder().encode(settings)) as? NSDictionary)
                for key in settings.keys {
                    let actual = try #require(fields[key] as? NSObject)
                    #expect(actual.isEqual(expected[key]))
                }
            }
            #expect(try await store.nextSyncBatch(guild: guild, now: now) == nil)
        }
    }
}
