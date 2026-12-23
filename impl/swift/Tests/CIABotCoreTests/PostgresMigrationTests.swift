import Foundation
import Testing
@testable import CIABotCore

enum PostgreSQLTestSchema {
    static var configured: Bool { ProcessInfo.processInfo.environment["CIABOT_TEST_POSTGRES_URL"] != nil }

    static func withSchema(
        _ body: (PostgreSQLConnection, String, PostgreSQLDatabase) async throws -> Void
    ) async throws {
        guard let url = ProcessInfo.processInfo.environment["CIABOT_TEST_POSTGRES_URL"] else {
            throw DatabaseLocation.ValidationError.invalidDatabaseLocation
        }
        let location = try PostgreSQLConnection(testURL: url)
        let schema = "ciabot_test_" + UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
        let admin = try await PostgreSQLDatabase.connect(location, schema: schema)
        do {
            // Plain CREATE establishes ownership for cleanup, even if startup or the test fails.
            try await admin.query("CREATE SCHEMA \"\(schema)\"")
            do { try await body(location, schema, admin) }
            catch {
                try await admin.query("DROP SCHEMA \"\(schema)\" CASCADE")
                throw error
            }
            try await admin.query("DROP SCHEMA \"\(schema)\" CASCADE")
        } catch {
            try? await admin.close()
            throw error
        }
        try await admin.close()
    }
}

// Migrations and writes take the same database-wide advisory lock, even in separate schemas.
extension PostgresIntegrationTests {
    private func openAndClose(_ location: PostgreSQLConnection, _ schema: String) async throws {
        let database = try await PostgreSQLDatabase.open(location, schema: schema)
        try await database.close()
    }

    private func versions(_ admin: PostgreSQLDatabase) async throws -> [Int] {
        try await admin.query("SELECT version FROM schema_migrations ORDER BY version").compactMap {
            $0.column("version")?.integer
        }
    }

    @Test func concurrentStartupAndReopen() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            async let first: Void = openAndClose(location, schema)
            async let second: Void = openAndClose(location, schema)
            _ = try await (first, second)
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
            try await openAndClose(location, schema)
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
        }
    }

    @Test func upgradeAndFailedMigrationPreservePopulatedV1() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            try await openAndClose(location, schema)
            try await admin.query("INSERT INTO raads_scores VALUES ('123', '456', 100)")
            try await admin.query("DROP INDEX tally_ranking, dossier_expiry, raads_ranking")
            try await admin.query("DROP TABLE sync_cursor, sync_seen, sync_versions")
            try await admin.query("DROP TABLE sync_deferred_tally_counts, sync_channel_items")
            try await admin.query("DELETE FROM schema_migrations WHERE version >= 2")
            // Conflict on the second v2 statement after the first index has been built.
            try await admin.query("CREATE INDEX dossier_expiry ON raads_scores (score)")
            await #expect(throws: PostgreSQLStoreError.schema) { try await openAndClose(location, schema) }
            #expect(try await versions(admin) == [1])
            let partialIndex = try await admin.query("SELECT 1 FROM pg_indexes WHERE schemaname = $1 AND indexname = 'tally_ranking'", [.text(schema)])
            #expect(partialIndex.isEmpty)
            let scores = try await admin.query("SELECT score FROM raads_scores WHERE guild_id = '123'")
            #expect(scores.first?.column("score")?.integer == 100)
            try await admin.query("DROP INDEX dossier_expiry")
            try await openAndClose(location, schema)
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
            let upgraded = try await admin.query("SELECT score FROM raads_scores WHERE user_id = '456'")
            #expect(upgraded.first?.column("score")?.integer == 100)
        }
    }

    @Test func upgradeFromV2RollsBackIncompleteSyncSchema() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let store = try await GuildStore.open(postgresql: location, schema: schema)
            try await store.observe(1)
            try await store.setRaadsScore(0, for: 1, user: 5)
            try await store.close()
            try await admin.query("DROP TABLE sync_cursor, sync_seen, sync_versions")
            try await admin.query("DROP TABLE sync_deferred_tally_counts, sync_channel_items")
            try await admin.query("DELETE FROM schema_migrations WHERE version >= 3")
            try await admin.query("CREATE TABLE sync_versions (conflict integer)")
            await #expect(throws: PostgreSQLStoreError.schema) { try await openAndClose(location, schema) }
            #expect(try await versions(admin) == [1, 2])
            let partial = try await admin.query("""
                SELECT tablename FROM pg_tables WHERE schemaname = $1 AND tablename IN ('sync_cursor', 'sync_seen')
                """, [.text(schema)])
            #expect(partial.isEmpty)
            try await admin.query("DROP TABLE sync_versions")
            let upgraded = try await GuildStore.open(postgresql: location, schema: schema)
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
            #expect(try await upgraded.raadsScore(for: 1, user: 5) == 0)
            #expect(try await upgraded.startSync(guild: 1, channel: 2, startingAfter: .max) == .max)
            try await upgraded.close()
        }
    }

    @Test func upgradingV3PreservesExistingDossierConsent() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let now = Date(timeIntervalSince1970: 1_800_000_000)
            let store = try await GuildStore.open(postgresql: location, schema: schema)
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            try await store.enlist(for: 1, user: 5, at: now) { _ in true }
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            try await store.close()
            try await admin.query("DROP TABLE sync_deferred_tally_counts, sync_channel_items")
            try await admin.query("ALTER TABLE sync_seen DROP COLUMN pending_count_author, DROP COLUMN pending_count_at")
            try await admin.query("DELETE FROM schema_migrations WHERE version >= 4")

            let upgraded = try await GuildStore.open(postgresql: location, schema: schema)
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
            try await upgraded.startSync(guild: 1, channel: 2, startingAfter: 0)
            let day = try GuildStore.day(at: now)
            try await upgraded.applySync(.init(events: [
                .record(user: 5, message: SyncRoleProtocol.firstID(at: now), day: day, totals: .init(messages: 1))
            ]), guild: 1, channel: 2, message: 1, now: now)
            #expect(try await upgraded.dossier(for: 1, user: 5, now: now)?.days[day]?.messages == 1)
            try await upgraded.close()
        }
    }

    @Test func upgradingV5PreservesDeferredTallyCredits() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let database = StoreContract { try await GuildStore.open(postgresql: location, schema: schema) }
            let test = SyncDeferredTallyTests()
            try await test.verifyDeferredTallyUpgrade(on: database) {
                try await test.simulateLegacyDeferredCredits(admin)
                try await admin.query("DELETE FROM schema_migrations WHERE version = 6")
            }
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6])
        }
    }

    @Test func refusesUnversionedAndFutureSchema() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            try await admin.query("CREATE TABLE unrelated (v integer)")
            await #expect(throws: PostgreSQLStoreError.schema) { try await openAndClose(location, schema) }
            let ledger = try await admin.query("SELECT 1 FROM pg_tables WHERE schemaname = $1 AND tablename = 'schema_migrations'", [.text(schema)])
            #expect(ledger.isEmpty)
            try await admin.query("DROP TABLE unrelated")
            try await openAndClose(location, schema)
            try await admin.query("INSERT INTO schema_migrations (version) VALUES (7)")
            await #expect(throws: PostgreSQLStoreError.schema) { try await openAndClose(location, schema) }
            #expect(try await versions(admin) == [1, 2, 3, 4, 5, 6, 7])
        }
    }

    @Test func probeRequiresExistingGuildsWithoutMutation() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            await #expect(throws: PostgreSQLStoreError.self) { try await PostgreSQLDatabase.probe(location, schema: schema) }
            let tables = try await admin.query("SELECT 1 FROM pg_tables WHERE schemaname = $1", [.text(schema)])
            #expect(tables.isEmpty)
            try await openAndClose(location, schema)
            try await PostgreSQLDatabase.probe(location, schema: schema)
            let guilds = try await admin.query("SELECT 1 FROM guilds")
            #expect(guilds.isEmpty)
        }
    }

    @Test func transactionsUseExplicitAccessModes() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let database = try await PostgreSQLDatabase.open(location, schema: schema)
            do {
                try await database.query("SET default_transaction_read_only = on")
                try await database.begin(writing: true)
                try await database.query("INSERT INTO guilds VALUES ('123', '{}')")
                try await database.commit()

                try await database.query("SET default_transaction_read_only = off")
                try await database.begin(writing: false)
                let guilds = try await database.query("SELECT id FROM guilds")
                #expect(guilds.map { $0.column("id")?.string } == ["123"])
                await #expect(throws: PostgreSQLStoreError.query) {
                    try await database.query("INSERT INTO guilds VALUES ('456', '{}')")
                }
                try await database.rollback()
            } catch {
                try? await database.close()
                throw error
            }
            try await database.close()
            let guilds = try await admin.query("SELECT id FROM guilds")
            #expect(guilds.map { $0.column("id")?.string } == ["123"])
        }
    }

    @Test func lockTimeoutReleasesReservationAndBrokenCommitRecovers() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let database = try await PostgreSQLDatabase.open(location, schema: schema)
            do {
                try await database.query("SET lock_timeout = '100ms'")
                try await admin.begin(writing: true)
                await #expect(throws: PostgreSQLStoreError.self) { try await database.begin(writing: true) }
                // Other schemas share the writer lock. Only the deliberate contention above needs a short timeout.
                try await database.query("RESET lock_timeout")
                try await admin.rollback()
                try await database.begin(writing: true)
                try await database.query("INSERT INTO raads_scores VALUES ('12', '34', 55)")
                let rows = try await database.query("SELECT pg_backend_pid() AS pid")
                let pid = try #require(rows.first?.column("pid")?.integer)
                try await admin.query("SELECT 1 FROM pg_terminate_backend($1::integer, 5000)", [.integer(pid)])
                await #expect(throws: PostgreSQLStoreError.uncertainCommit) { try await database.commit() }
                try await database.begin(writing: false)
                let scores = try await database.query("SELECT 1 FROM raads_scores")
                #expect(scores.isEmpty)
                try await database.commit()
            } catch {
                try? await admin.rollback()
                try? await database.close()
                throw error
            }
            try await database.close()
        }
    }

    @Test func idleTransactionTimeoutReleasesOrphanedWriteLock() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, admin in
            let timeout = try await admin.query("""
                SELECT setting::integer AS milliseconds, source FROM pg_catalog.pg_settings
                WHERE name = 'idle_in_transaction_session_timeout'
                """)
            #expect(timeout.first?.column("milliseconds")?.integer == 30_000)
            #expect(timeout.first?.column("source")?.string == "client")

            let holder = try await PostgreSQLDatabase.open(location, schema: schema)
            do {
                try await holder.begin(writing: true)
                try await holder.query("INSERT INTO guilds VALUES ('123', '{}')")
                let rows = try await holder.query("SELECT pg_backend_pid() AS pid")
                let pid = try #require(rows.first?.column("pid")?.integer)
                let locks = try await admin.query("""
                    SELECT 1 FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND pid = $1 AND granted
                    """, [.integer(pid)])
                try #require(locks.count == 1)
                try await holder.query("SET LOCAL idle_in_transaction_session_timeout = '250ms'")

                // Acquiring the same lock waits for PostgreSQL to abort the idle transaction.
                try await admin.begin(writing: true)
                let guilds = try await admin.query("SELECT id FROM guilds")
                #expect(guilds.isEmpty)
                try await admin.query("INSERT INTO guilds VALUES ('456', '{}')")
                try await admin.commit()
                await #expect(throws: PostgreSQLStoreError.uncertainCommit) { try await holder.commit() }
                try await holder.begin(writing: false)
                let committed = try await holder.query("SELECT id FROM guilds")
                #expect(committed.map { $0.column("id")?.string } == ["456"])
                try await holder.commit()
            } catch {
                try? await admin.rollback()
                try? await holder.close()
                throw error
            }
            try await holder.close()
        }
    }
}
