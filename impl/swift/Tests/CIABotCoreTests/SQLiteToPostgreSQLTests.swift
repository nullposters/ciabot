import Foundation
import Testing
@testable import CIABotCore

@Suite(.enabled(if: PostgreSQLTestSchema.configured))
struct SQLiteToPostgreSQLTests {
    @Test func copiesSwiftDatabaseAndRefusesToOverwrite() async throws {
        let sqlite = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: sqlite.directory) }
        let guild = UInt64.max
        let now = Date(timeIntervalSince1970: 86_400.625)
        try await sqlite.withStore { store in
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
            let tally = try TallyDefinition(name: "second", words: [MatchTerm(text: "test")], reaction: "👀")
            try await store.createTally(tally, for: guild)
            try await store.recordMatch("second", for: guild, originalAuthorID: 9, at: now)
            try await store.enlist(for: guild, user: 9, at: now) { _ in true }
            let token = try #require(try await store.enlistment(for: guild, user: 9))
            try await store.recordDossier(token, at: now, channel: 12, replyAuthor: nil,
                                          redacted: false, scored: false, interest: nil) { _ in true }
            try await store.setRaadsScore(0, for: guild - 1, user: 9)
        }
        let sourceBytes = try Data(contentsOf: URL(fileURLWithPath: sqlite.path))
        try await PostgreSQLTestSchema.withSchema { connection, schema, admin in
            let postgres = StoreContract { try await GuildStore.open(postgresql: connection, schema: schema) }
            try await postgres.withStore { _ in }
            try await admin.query("ALTER TABLE raads_scores ADD CONSTRAINT reject_zero CHECK (score > 0)")
            await #expect(throws: SQLiteToPostgreSQL.Failure.copy) {
                try await SQLiteToPostgreSQL.copy(sourcePath: sqlite.path, destination: connection, schema: schema)
            }
            #expect(try await admin.query("SELECT id FROM guilds").isEmpty)
            try await admin.query("ALTER TABLE raads_scores DROP CONSTRAINT reject_zero")
            #expect(try await SQLiteToPostgreSQL.copy(sourcePath: sqlite.path, destination: connection, schema: schema) == 7)
            await #expect(throws: SQLiteToPostgreSQL.Failure.destinationNotEmpty) {
                try await SQLiteToPostgreSQL.copy(sourcePath: sqlite.path, destination: connection, schema: schema)
            }
            try await postgres.withStore { store async throws -> Void in
                #expect(try await store.tallies(for: guild).all.map(\.name) == ["js", "second"])
                #expect(try await store.activityData(for: guild, includeDossiers: true, now: now).tallies?["second"]?[9]?.total == 1)
                #expect(try await store.dossier(for: guild, user: 9, now: now)?.days[1]?.messages == 1)
                #expect(try await store.raadsScore(for: guild - 1, user: 9) == 0)
            }
        }
        #expect(try Data(contentsOf: URL(fileURLWithPath: sqlite.path)) == sourceBytes)
    }
}
