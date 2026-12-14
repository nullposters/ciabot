import Foundation
import Testing
@testable import CIABotCore

@Suite struct RaadsDataFileFixtures {
    struct Fixture: Decodable {
        let dataFiles: [Row]

        enum CodingKeys: String, CodingKey { case dataFiles = "data_files" }

        struct Row: Decodable, CustomTestStringConvertible {
            let name: String
            let file: ActivityFixtureValue
            let before, want: [String: Int]?
            let ignored: [String]?
            let invalid: Bool?
            var testDescription: String { name }
        }
    }

    @Test(arguments: try SharedFixtures.load("raads.json", as: Fixture.self).dataFiles)
    func dataFiles(_ row: Fixture.Row) async throws {
        let bytes = try JSONEncoder().encode(row.file)
        if row.invalid == true {
            #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(bytes) }
            return
        }

        let file = try ActivityDataFile.decode(bytes)
        let before = row.before ?? [:]
        let want = try #require(row.want)
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let guild: UInt64 = 1
        let now = Date(timeIntervalSince1970: 600)
        try await db.withStore { store in
            try await store.observe(guild)
            for (user, score) in before {
                try await store.setRaadsScore(score, for: guild, user: try #require(UInt64(user)))
            }
            let preview = try await store.importActivity(file, for: guild, now: now, apply: false)
            #expect(preview.ignored == (row.ignored ?? []))
            #expect(preview.changed == (before != want))
            #expect(try await exportedScores(store, guild: guild, now: now) == before)
            let result = try await store.importActivity(file, for: guild, now: now, apply: true)
            #expect(result.changes == preview.changes)
            #expect(result.ignored == preview.ignored)
            #expect(try await exportedScores(store, guild: guild, now: now) == want)
            let repeated = try await store.importActivity(file, for: guild, now: now, apply: true)
            #expect(!repeated.changed)
        }
        try await db.withStore { store in
            let saved = try await exportedScores(store, guild: guild, now: now)
            #expect(saved == want)
        }
    }

    private func exportedScores(_ store: GuildStore, guild: UInt64, now: Date) async throws -> [String: Int] {
        let export = try await store.activityData(for: guild, includeDossiers: false, now: now).encode()
        let scores = try #require(ActivityDataFile.decode(export).raads)
        return Dictionary(uniqueKeysWithValues: scores.map { (String($0.key), $0.value) })
    }

    @Test func exportIncludesEveryScoreAndOnlyTheCurrentGuild() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let now = Date(timeIntervalSince1970: 600)
        try await db.withStore { store in
            try await store.observe(11)
            try await store.setRaadsScore(240, for: 12, user: 1)
            #expect(try await exportedScores(store, guild: 11, now: now).isEmpty)
            var want = [String: Int]()
            for user in UInt64(1)...12 {
                let score = Int(user) - 1
                try await store.setRaadsScore(score, for: 11, user: user)
                want[String(user)] = score
            }
            #expect(try await exportedScores(store, guild: 11, now: now) == want)
        }
    }

    @Test(arguments: ["true", "1.0", "1e0", "null"])
    func rejectsNonintegerScore(_ score: String) {
        let bytes = Data(#"{"ciabot_data":1,"raads":[{"user":"1","score":\#(score)}]}"#.utf8)
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(bytes) }
    }

    @Test func failedScoreWriteRollsBackEarlierChanges() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let now = Date(timeIntervalSince1970: 600)
        let file = try ActivityDataFile.decode(Data(#"""
            {"ciabot_data":1,"pause":"forever","raads":[{"user":"1","score":0},{"user":"2","score":240}]}
            """#.utf8))
        try await db.withStore { store in
            try await store.observe(11)
            try await store.setRaadsScore(100, for: 11, user: 1)
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    CREATE TRIGGER fail_score BEFORE INSERT ON raads_scores
                    WHEN NEW.user_id = '2'
                    BEGIN SELECT RAISE(ABORT, 'test score failure'); END
                    """)
            }
            await #expect(throws: (any Error).self) {
                try await store.importActivity(file, for: 11, now: now, apply: true)
            }
            #expect(try await exportedScores(store, guild: 11, now: now) == ["1": 100])
            #expect(try await store.settings(for: 11).pausedForever == false)
        }
    }
}
