import Foundation
import Testing
@testable import CIABotCore

// Each case opens an administrative connection and one or more store handles.
@Suite(.serialized, .enabled(if: PostgreSQLTestSchema.configured))
struct PostgresIntegrationTests {
    @Test func displacedTallyCooldownAfterReopen() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            try await SyncStoreTests().verifyDisplacedCooldown(on: database)
        }
    }

    @Test(arguments: [false, true])
    func deferredPeerCountAfterRestart(reset: Bool) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            try await SyncChangesTests().verifyDeferredCredit(reset: reset, on: database)
        }
    }

    @Test(arguments: SyncDeferredTallyTests.Change.allCases)
    func deferredTallyCounts(_ change: SyncDeferredTallyTests.Change) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            try await SyncDeferredTallyTests().verifyDeferredTallyCounts(change, on: database)
        }
    }

    @Test func deferredReplacementDisplacesLocalCredit() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            try await SyncDeferredTallyTests().verifyDeferredReplacementDisplacesLocalCredit(on: database)
        }
    }

    @Test("Shared sync cases on PostgreSQL", arguments: try SharedFixtures.cases("sync.json", as: SyncFixtures.Row.self))
    func sync(_ row: SyncFixtures.Row) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            try await SyncFixtures().verify(row, on: StoreContract {
                try await GuildStore.open(postgresql: location, schema: schema)
            })
        }
    }

    @Test func failedSyncCursorWriteIsRetryable() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            let now = Date(timeIntervalSince1970: 1_800_000_000)
            let source = SyncRoleProtocol.firstID(at: now)
            let envelope = SyncEnvelope(events: [
                .count(tally: "js", user: 5, message: source, at: now),
                .dossier(user: 5, enlisted: now, days: nil),
                .record(user: 5, message: source, day: try GuildStore.day(at: now), totals: .init(messages: 1)),
                .raads(user: 5, score: 0)
            ])
            try await database.withStore { store in
                try await store.observe(1)
                try await store.startSync(guild: 1, channel: 2, startingAfter: 9)
                try await admin.query("ALTER TABLE sync_cursor ADD CONSTRAINT test_cursor CHECK (message <> '10')")
                await #expect(throws: PostgreSQLStoreError.query) {
                    try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
                }
                #expect(try await store.syncCursor(guild: 1, channel: 2) == 9)
                for table in ["sync_seen", "sync_versions", "tally_counts", "dossier_people", "dossier_days", "raads_scores"] {
                    #expect(try await admin.query("SELECT 1 FROM \(table)").isEmpty)
                }
                try await admin.query("ALTER TABLE sync_cursor DROP CONSTRAINT test_cursor")
            }
            try await database.withStore { store in
                #expect(try await store.startSync(guild: 1, channel: 2, startingAfter: 11) == 9)
                try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
                try await store.applySync(envelope, guild: 1, channel: 2, message: 11, now: now)
                let data = try await store.activityData(for: 1, includeDossiers: true, now: now)
                #expect(data.tallies?["js"]?[5]?.total == 1)
                #expect(data.dossiers?[5]?.days.values.first?.messages == 1)
                #expect(data.raads == [5: 0])
                #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
            }
        }
    }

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

    private func trackInserts(into tables: String..., using admin: PostgreSQLDatabase) async throws {
        // Count successful INSERT statements in a sequence, which survives rollback.
        try await admin.query("CREATE SEQUENCE test_insert_statements")
        try await admin.query("""
            CREATE FUNCTION test_record_insert() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN
                PERFORM nextval('test_insert_statements');
                RETURN NULL;
            END;
            $$
            """)
        for table in tables {
            try await admin.query("""
                CREATE TRIGGER test_record_insert AFTER INSERT ON \(table)
                FOR EACH STATEMENT EXECUTE FUNCTION test_record_insert()
                """)
        }
    }

    private func successfulInserts(using admin: PostgreSQLDatabase) async throws -> Int {
        let rows = try await admin.query("""
            SELECT CASE WHEN is_called THEN last_value ELSE 0 END AS count
            FROM test_insert_statements
            """)
        return try #require(rows.first?.column("count")?.integer)
    }

    @Test func largeActivityImportsUseBoundedInsertBatches() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let contract = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            try await contract.withStore { store in
                let now = Date(timeIntervalSince1970: 86_400)
                try await store.observe(1)
                try await trackInserts(into: "raads_scores", "dossier_people", "dossier_days", using: admin)

                let scores = Dictionary(uniqueKeysWithValues: (1...100_000).map { (UInt64($0), $0 % 241) })
                _ = try await store.importActivity(.init(raads: scores), for: 1, now: now, apply: true)
                #expect(try await successfulInserts(using: admin) == 334)
                let rows = try await admin.query("SELECT count(*) AS total FROM raads_scores")
                #expect(rows.first?.column("total")?.integer == scores.count)

                let snapshot = DossierSnapshot(enlistedAt: now, days: [1: .init(messages: 1)])
                let dossiers = Dictionary(uniqueKeysWithValues: (1...601).map { (UInt64($0), snapshot) })
                _ = try await store.importActivity(.init(dossiers: dossiers), for: 1, now: now, apply: true)
                // Three batches of people and three of their daily totals.
                #expect(try await successfulInserts(using: admin) == 334 + 3 + 3)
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
                    try await trackInserts(into: "tally_counts", using: admin)
                    try await admin.query("""
                        ALTER TABLE tally_counts ADD CONSTRAINT test_reject_author
                        CHECK (author_id <> '18446744073709551615')
                        """)
                    await #expect(throws: PostgreSQLStoreError.query) {
                        try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    }
                    #expect(try await successfulInserts(using: admin) == 1)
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
            var replacement = try ActivityDataFile.decode(Data(#"""
                {"ciabot_data":1,"pause":90000.125,
                 "tallies":[{"name":"js","counts":[{"user":"5","count":27,"last":86400.25}]}],
                 "dossiers":[{"user":"8","enlisted":2.25,"days":[{"day":1,"totals":{"messages":7}}]}]}
                """#.utf8))
            replacement.raads = Dictionary(uniqueKeysWithValues: (1...300).map { (UInt64($0), 100) }
                + [(UInt64.max, 123)])
            try await contract.withStore { writer in
                try await writer.observe(guild)
                _ = try await writer.importActivity(baseline, for: guild, now: now, apply: true)
                try await contract.withStore { reader in
                    let consent = try await #require(reader.enlistment(for: guild, user: 8))
                    let preview = try await writer.importActivity(replacement, for: guild, now: now, apply: false)
                    #expect(preview.changes.count == 4)
                    #expect(preview.changes.last == "RAADS-R scores: 301 to import, including 1 replacements.")

                    // The second score batch fails after settings, tally counts, dossiers and the first score batch.
                    try await trackInserts(into: "raads_scores", using: admin)
                    try await admin.query("ALTER TABLE raads_scores ADD CONSTRAINT test_reject_score CHECK (score <> 123)")
                    try await writer.startSync(guild: guild, channel: 2, startingAfter: 0)
                    await #expect(throws: PostgreSQLStoreError.query) {
                        try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    }
                    #expect(try await writer.nextSyncBatch(guild: guild, now: now) == nil)
                    #expect(try await successfulInserts(using: admin) == 1)
                    let rolledBack = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try rolledBack.encode() == baseline.encode())
                    #expect(try await reader.enlistment(for: guild, user: 8) == consent)

                    try await admin.query("ALTER TABLE raads_scores DROP CONSTRAINT test_reject_score")
                    let retry = try await writer.importActivity(replacement, for: guild, now: now, apply: true)
                    #expect(retry.changes == preview.changes)
                    let batch = try #require(try await writer.nextSyncBatch(guild: guild, now: now))
                    let sync = try #require(SyncEnvelope.decode(batch.data, guild: guild))
                    #expect(sync.events.count == 304) // Pause, tally, dossier and every supplied score.
                    let committed = try await reader.activityData(for: guild, includeDossiers: true, now: now)
                    #expect(try committed.encode() == replacement.encode())
                    #expect(try await reader.enlistment(for: guild, user: 8) != consent)
                }
            }
        }
    }
}
