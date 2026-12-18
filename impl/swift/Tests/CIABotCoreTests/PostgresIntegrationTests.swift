import Foundation
import Testing
@testable import CIABotCore

// Each case opens an administrative connection and one or more store handles.
@Suite(.serialized, .enabled(if: PostgreSQLTestSchema.configured))
struct PostgresIntegrationTests {
    @Test(arguments: try StoreContract.scenarios())
    func persistence(_ scenario: StoreContract.Scenario) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            try await scenario.run(StoreContract { try await GuildStore.open(postgresql: location, schema: schema) })
        }
    }

    @Test("TOML import, validation and typed re-export", arguments: try SettingsFileCase.cases())
    func settingsFile(_ row: SettingsFileCase) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            try await row.verify(StoreContract { try await GuildStore.open(postgresql: location, schema: schema) })
        }
    }

    enum Transfer: String, CaseIterable, Sendable, CustomTestStringConvertible {
        case sqliteToPostgres = "SQLite to PostgreSQL"
        case postgresToSQLite = "PostgreSQL to SQLite"

        var testDescription: String { rawValue }
    }

    @Test(arguments: Transfer.allCases)
    func portableTransfer(_ direction: Transfer) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let sqlite = StoreContract { try await GuildStore.open(settings: database.settings) }
            let postgres = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            let (source, destination) = switch direction {
            case .sqliteToPostgres: (sqlite, postgres)
            case .postgresToSQLite: (postgres, sqlite)
            }

            let guild = UInt64.max
            let now = Date(timeIntervalSince1970: 86_400.625)
            let inventory = GuildInventory(channels: [9_007_199_254_740_993], roles: [], stickers: [])
            let settings = try SettingsImport(Data("""
                format = 1
                enabled = false
                channel_mode = "allow"
                channels = [9007199254740993]
                exclusions = [{ user = 91, features = ["tallies"] }]
                dossiers_enabled = true

                [[tallies]]
                name = "zeta"
                reaction = "👀"
                words = { word = ["zeta"] }

                [[tallies]]
                name = "alpha"
                reaction = "☕"
                topic = ["coffee shops"]
                topic_threshold = 65
                """.utf8))
            let activity = try ActivityDataFile.decode(Data(#"""
                {"ciabot_data":1,"pause":90000.125,
                 "tallies":[{"name":"zeta","counts":[{"user":"18446744073709551615","count":27,"last":86400.25}]},
                            {"name":"alpha","counts":[]}],
                 "dossiers":[{"user":"8","enlisted":1.125,"days":[{"day":1,"totals":{"messages":3}}]}],
                 "raads":[{"user":"5","score":0},{"user":"8","score":123}]}
                """#.utf8))
            try await source.withStore { store in
                try await store.observe(guild)
                let configured = try await settings.process(store: store, guild: guild, inventory: inventory, apply: true)
                #expect(!configured.changes.isEmpty && configured.skipped.isEmpty)
                let imported = try await store.importActivity(activity, for: guild, now: now, apply: true)
                #expect(imported.changes.count == 4)
            }
            let exported = try await source.withStore { reopened in
                try await SettingsFile.exportWithData(store: reopened, guild: guild, includeDossiers: true, now: now)
            }
            let exportedSettings = try PortableSettingsValue.decode(exported.settings)
            let exportedData = try ActivityDataFile.decode(exported.data)
            #expect(exportedSettings["channels"] == .list([.integer(9_007_199_254_740_993)]))
            #expect(try exportedData.encode() == activity.encode())

            try await destination.withStore { store in
                try await store.observe(guild)
                let imported = try SettingsImport(exported.settings)
                let configured = try await imported.process(store: store, guild: guild, inventory: inventory, apply: true)
                #expect(!configured.changes.isEmpty && configured.skipped.isEmpty)
                let applied = try await store.importActivity(exportedData, for: guild, now: now, apply: true)
                #expect(applied.changes.count == 4 && applied.skipped.isEmpty)
            }
            try await destination.withStore { reopened in
                let copied = try await SettingsFile.exportWithData(store: reopened, guild: guild, includeDossiers: true, now: now)
                #expect(try PortableSettingsValue.decode(copied.settings) == exportedSettings)
                #expect(try await reopened.tallies(for: guild).all.map(\.name) == ["zeta", "alpha"])
                let copiedData = try ActivityDataFile.decode(copied.data)
                #expect(copiedData.pause == exportedData.pause)
                #expect(copiedData.tallies == exportedData.tallies)
                #expect(copiedData.dossiers == exportedData.dossiers)
                #expect(copiedData.raads == exportedData.raads)
            }
        }
    }

    @Test func laterTallyBatchFailureRollsBack() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let contract = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            let guild: UInt64 = 11
            let now = Date(timeIntervalSince1970: 86_400.625)
            let count = TallyCount(total: 27, lastCountedAt: now)
            let counts = Dictionary(uniqueKeysWithValues: (1...300).map { (UInt64($0), count) }
                + [(UInt64.max, count)])
            let baseline = ActivityDataFile(pause: .cleared, tallies: ["js": [5: count]], dossiers: [:], raads: [:])
            let replacement = ActivityDataFile(pause: .forever, tallies: ["js": counts], dossiers: [:], raads: [:])

            try await contract.withStore { writer in
                try await writer.observe(guild)
                _ = try await writer.importActivity(baseline, for: guild, now: now, apply: true)
                try await contract.withStore { reader in
                    // Count successful INSERT statements in a sequence, which survives rollback.
                    try await admin.query("CREATE SEQUENCE test_tally_insert_statements")
                    try await admin.query("""
                        CREATE FUNCTION test_record_tally_insert() RETURNS trigger LANGUAGE plpgsql AS $$
                        BEGIN
                            PERFORM nextval('test_tally_insert_statements');
                            RETURN NULL;
                        END;
                        $$
                        """)
                    try await admin.query("""
                        CREATE TRIGGER test_record_tally_insert AFTER INSERT ON tally_counts
                        FOR EACH STATEMENT EXECUTE FUNCTION test_record_tally_insert()
                        """)
                    try await admin.query("""
                        ALTER TABLE tally_counts ADD CONSTRAINT test_reject_author
                        CHECK (author_id <> '18446744073709551615')
                        """)
                    await #expect(throws: PostgreSQLStoreError.query) {
                        try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    }
                    let inserts = try await admin.query("""
                        SELECT CASE WHEN is_called THEN last_value ELSE 0 END AS count
                        FROM test_tally_insert_statements
                        """)
                    #expect(inserts.first?.column("count")?.integer == 1)
                    let rolledBack = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try rolledBack.encode() == baseline.encode())

                    try await admin.query("ALTER TABLE tally_counts DROP CONSTRAINT test_reject_author")
                    let retry = try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    #expect(retry.changes.count == 2)
                    let committed = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try committed.encode() == replacement.encode())
                }
            }
        }
    }

    @Test func lateActivityImportFailureRollsBack() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let contract = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            let guild: UInt64 = 11
            let now = Date(timeIntervalSince1970: 86_400.625)
            let baseline = try ActivityDataFile.decode(Data(#"""
                {"ciabot_data":1,"pause":null,
                 "tallies":[{"name":"js","counts":[{"user":"5","count":10,"last":86399.25}]}],
                 "dossiers":[{"user":"8","enlisted":1.125,"days":[{"day":1,"totals":{"messages":3}}]}],
                 "raads":[{"user":"5","score":80}]}
                """#.utf8))
            let replacement = try ActivityDataFile.decode(Data(#"""
                {"ciabot_data":1,"pause":90000.125,
                 "tallies":[{"name":"js","counts":[{"user":"5","count":27,"last":86400.25}]}],
                 "dossiers":[{"user":"8","enlisted":2.25,"days":[{"day":1,"totals":{"messages":7}}]}],
                 "raads":[{"user":"5","score":100},{"user":"8","score":123}]}
                """#.utf8))
            try await contract.withStore { writer in
                try await writer.observe(guild)
                _ = try await writer.importActivity(baseline, for: guild, now: now, apply: true)
                try await contract.withStore { reader in
                    let consent = try await #require(reader.enlistment(for: guild, user: 8))
                    let preview = try await writer.importActivity(replacement, for: guild, now: now, apply: false)
                    #expect(preview.changes.count == 4)

                    // The scores run after settings, tally counts and dossiers. User 8 writes last.
                    try await admin.query("ALTER TABLE raads_scores ADD CONSTRAINT test_reject_score CHECK (score <> 123)")
                    await #expect(throws: PostgreSQLStoreError.query) {
                        try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    }
                    let rolledBack = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try rolledBack.encode() == baseline.encode())
                    #expect(try await reader.enlistment(for: guild, user: 8) == consent)

                    try await admin.query("ALTER TABLE raads_scores DROP CONSTRAINT test_reject_score")
                    let retry = try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    #expect(retry.changes == preview.changes)
                    let committed = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try committed.encode() == replacement.encode())
                    #expect(try await reader.enlistment(for: guild, user: 8) != consent)
                }
            }
        }
    }
}
