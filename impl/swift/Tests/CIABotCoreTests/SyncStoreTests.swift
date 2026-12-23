import Foundation
import SQLiteNIO
import Testing

@testable import CIABotCore

struct SyncStoreTests {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    @Test func upgradingSQLitePreservesExistingDossierConsent() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            try await store.enlist(for: 1, user: 5, at: now) { _ in true }
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
        }
        try await db.withSQL { sql in
            _ = try await sql.query("DROP TABLE sync_deferred_tally_counts")
            _ = try await sql.query("DROP TABLE sync_channel_items")
            _ = try await sql.query("ALTER TABLE sync_seen DROP COLUMN pending_count_author")
            _ = try await sql.query("ALTER TABLE sync_seen DROP COLUMN pending_count_at")
        }
        try await db.withStore { store in
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            let day = try GuildStore.day(at: now)
            try await store.applySync(.init(events: [
                .record(user: 5, message: SyncRoleProtocol.firstID(at: now), day: day, totals: .init(messages: 1))
            ]), guild: 1, channel: 2, message: 1, now: now)
            #expect(try await store.dossier(for: 1, user: 5, now: now)?.days[day]?.messages == 1)
        }
    }

    @Test("A displaced tally credit keeps its cooldown through restart until a later local reset")
    func displacedTallyCooldownAfterReopen() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await verifyDisplacedCooldown(on: StoreContract { try await GuildStore.open(settings: db.settings) })
    }

    func verifyDisplacedCooldown(on db: StoreContract) async throws {
        let first = SyncRoleProtocol.firstID(at: now)
        try await db.withStore { store in
            try await store.observe(1)
            try await store.createTally(.init(name: "slow", words: [.init(text: "js")], reaction: "👀", cooldownSeconds: 60), for: 1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            let credit = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now, messageID: first)
            #expect(credit.count?.total == 1)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            await store.acknowledgeSync(batch, message: 2)
            try await store.applySync(.init(events: [.counts(tally: "slow", counts: [:])]),
                                      guild: 1, channel: 2, message: 1, now: now)
        }
        try await db.withStore { store in
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            let duringReplay = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now + 2, messageID: first + 1)
            #expect(duringReplay.count == nil)

            try await store.resetTally("slow", for: 1)
            let afterReset = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now + 4, messageID: first + 2)
            #expect(afterReset.count?.total == 1)
        }
    }

    @Test("A failed cursor write rolls back every event, its version and both levels of deduplication")
    func rollbackAndReopen() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let envelope = SyncEnvelope(events: [
            .count(tally: "js", user: 8, message: SyncRoleProtocol.firstID(at: now), at: now),
            .raads(user: 8, score: 0),
        ])
        try await db.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 9)
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    CREATE TRIGGER reject_cursor BEFORE UPDATE ON sync_cursor
                    BEGIN SELECT RAISE(ABORT, 'write failed'); END
                    """)
            }
            await #expect(throws: (any Error).self) {
                try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
            }
        }
        try await db.withSQL { sql in
            _ = try await sql.query("DROP TRIGGER reject_cursor")
            for table in ["sync_versions", "sync_seen", "tally_counts", "raads_scores"] {
                #expect(try await sql.query("SELECT * FROM \(table)").isEmpty)
            }
        }
        try await db.withStore { store in
            #expect(try await store.startSync(guild: 1, channel: 2, startingAfter: 100) == 9)
            try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
        }
        try await db.withStore { store in
            #expect(try await store.startSync(guild: 1, channel: 2, startingAfter: 100) == 10)
            try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
            try await store.applySync(envelope, guild: 1, channel: 2, message: 11, now: now)
            let result = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(result.tallies?["js"]?[8]?.total == 1)
            #expect(result.raads == [8: 0])
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
            #expect(try await store.syncCursor(guild: 1, channel: 3) == nil)
            try await store.observe(4)
            await #expect(throws: GuildStore.StoreError.unknownGuild(4)) {
                try await store.applySync(envelope, guild: 4, channel: 2, message: 12, now: now)
            }
            #expect(try await store.syncCursor(guild: 4, channel: 2) == nil)
        }
    }

    @Test("A late snapshot preserves newer values and tombstones, including numeric ID and array order")
    func reverseOrder() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await store.observe(1)
            let file = try await SettingsFile.export(store: store, guild: 1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            try await store.applySync(.init(events: [
                .raads(user: 4, score: 99), .raads(user: 4, score: nil), .raads(user: 5, score: 0),
                .dossier(user: 6, enlisted: nil, days: nil), .pause(.forever),
                .counts(tally: "js", counts: [6: .init(total: 5, lastCountedAt: now)]),
            ]), guild: 1, channel: 2, message: UInt64.max, now: now)
            var data = ActivityDataFile()
            data.raads = [4: 77, 7: 10]
            data.dossiers = [6: .init(enlistedAt: now, days: [:])]
            data.pause = .cleared
            try await store.applySync(.init(events: [
                .state(settings: String(decoding: file, as: UTF8.self), data: data), .raads(user: 7, score: 11)
            ]), guild: 1, channel: 2, message: 100, now: now)
            try await store.applySync(.init(events: [
                .raads(user: 8, score: 3), .settings("format = 1\n"), .dossier(user: 9, enlisted: now, days: nil),
                .count(tally: "js", user: 6, message: SyncRoleProtocol.firstID(at: now), at: now.addingTimeInterval(-10)),
            ]), guild: 1, channel: 2, message: 99, now: now)
            let result = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(result.raads == [5: 0, 7: 11])
            #expect(result.dossiers?.isEmpty == true)
            #expect(result.pause == .forever)
            #expect(result.tallies?["js"]?[6] == .init(total: 6, lastCountedAt: now))
            #expect(try await store.syncCursor(guild: 1, channel: 2) == UInt64.max)
        }
    }

    @Test("Neither malformed half of a push can erase records or advance a replacement version")
    func invalidSnapshot() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let input = Data(#"""
            {"ciabot_sync":1,"server":"1","events":[
              {"type":"state","settings":"format=1\nenabled=false","data":{"ciabot_data":2}},
              {"type":"state","settings":"format=1\nenabled=0","data":{"ciabot_data":1}},
              {"type":"future"},{"type":"raads","user":"42","score":0}]}
            """#.utf8)
        let envelope = try #require(SyncEnvelope.decode(input, guild: 1))
        try await db.withStore { store in
            try await store.observe(1)
            try await store.setRaadsScore(20, for: 1, user: 5)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            let skipped = try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now)
            #expect(skipped == [0, 1])
            #expect(try await store.settings(for: 1).enabled)
            #expect(try await store.tallies(for: 1).all.map(\.name) == ["js"])
            #expect(try await store.raadsScore(for: 1, user: 5) == 20)
            #expect(try await store.raadsScore(for: 1, user: 42) == 0)
            try await store.applySync(.init(events: [.pause(.forever)]), guild: 1, channel: 2, message: 9, now: now)
            #expect(try await store.settings(for: 1).pausedForever)
        }
    }

    enum DossierReceipt: CaseIterable {
        case selfMatchingEnlistment, selfChangedEnlistment, peer
    }

    @Test("A self dossier replacement preserves queued consent only for a matching enlistment",
          arguments: [true, false], DossierReceipt.allCases)
    func dossierReplacementConsent(push: Bool, receipt: DossierReceipt) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let day = try GuildStore.day(at: now)
        let source = SyncRoleProtocol.firstID(at: now)
        let enlisted = now.addingTimeInterval(-60)
        let initialMessages = push ? 0 : 3
        let frozenDossier = DossierSnapshot(enlistedAt: enlisted, days: push ? [:] : [day: .init(messages: initialMessages)])
        let preservesConsent = receipt == .selfMatchingEnlistment
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            try await store.enlist(for: 1, user: 8, at: enlisted) { _ in true }
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })

            if !push {
                let file = ActivityDataFile(dossiers: [8: frozenDossier])
                _ = try await store.importActivity(file, for: 1, now: now, apply: true)
            }
            let delivery = try await store.prepareSyncDelivery(guild: 1, now: now, push: push)
            let importBatch = delivery.batches.first
            let bytes = try #require(push ? delivery.snapshot : importBatch?.data)
            let replacement = try #require(SyncEnvelope.decode(bytes, guild: 1))

            if receipt == .selfChangedEnlistment {
                // History can contain a self post from before sync was restarted with different consent.
                await store.stopSync()
                try #require(try await store.forget(for: 1, user: 8))
                try #require(try await store.enlist(for: 1, user: 8, at: now) { _ in true })
                try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            }

            let first = await store.queueDossierIntake(guild: 1, user: 8, roles: [], timestamp: now, content: "hello")
            let second = await store.queueDossierIntake(guild: 1, user: 8, roles: [], timestamp: now, content: "hello again")
            let completed = try #require(try await first.value)
            let inFlight = try #require(try await second.value)
            try #require(try await store.recordDossier(completed.enlistment, at: now, channel: 7, replyAuthor: nil,
                                                      redacted: false, scored: false, interest: nil, messageID: source) { _ in true })

            if let importBatch { await store.acknowledgeSync(importBatch, message: 1) }
            try await store.applySync(replacement, guild: 1, channel: 2, message: 1, now: now, isSelf: receipt != .peer)
            #expect(try await store.dossier(for: 1, user: 8, now: now) == frozenDossier)
            let recorded = try await store.recordDossier(inFlight.enlistment, at: now, channel: 7, replyAuthor: nil,
                                                        redacted: false, scored: false, interest: nil, messageID: source + 1) { _ in true }
            #expect(recorded == preservesConsent)

            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            let records = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            await store.acknowledgeSync(batch, message: 2)
            try await store.applySync(records, guild: 1, channel: 2, message: 2, now: now, isSelf: true)
            #expect(try await store.dossier(for: 1, user: 8, now: now)?.days[day]?.messages == initialMessages + (preservesConsent ? 2 : 1))
        }
    }

    @Test("Local tally deletion masks peer replacements and keeps peer credits deduplicated after recreation",
          arguments: [false, true])
    func pendingTallyDeletion(prepared: Bool) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let count = SyncEnvelope(events: [
            .count(tally: "js", user: 8, message: SyncRoleProtocol.firstID(at: now), at: now)
        ])
        let peerChanges = SyncEnvelope(events: count.events + [
            .counts(tally: "js", counts: [8: .init(total: 5, lastCountedAt: now)])
        ])
        try await db.withStore { store in
            try await store.observe(1)
            let settings = try await SettingsFile.export(store: store, guild: 1)
            let tally = try #require(try await store.tallies(for: 1).all.first { $0.name == "js" })
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            try await store.deleteTally("js", for: 1)
            if prepared {
                _ = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            }

            #expect(try await store.applySync(peerChanges, guild: 1, channel: 2, message: 1, now: now).isEmpty)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            let deletion = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            await store.acknowledgeSync(batch, message: 2)
            if prepared {
                try await store.createTally(tally, for: 1)
                #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
            }
            try await store.applySync(deletion, guild: 1, channel: 2, message: 2, now: now, isSelf: true)
            #expect(try await store.applySync(count, guild: 1, channel: 2, message: 3, now: now) == [0])

            try await store.applySync(.init(events: [.settings(String(decoding: settings, as: UTF8.self))]),
                                      guild: 1, channel: 2, message: 4, now: now)
            #expect(try await store.applySync(count, guild: 1, channel: 2, message: 5, now: now).isEmpty)
            #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
        }
    }

    @Test("A pending tally reset still reports counts for a tally missing from channel history", arguments: [false, true])
    func missingTallyWithPendingReset(prepared: Bool) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let counts: [UInt64: TallyCount] = [8: .init(total: 5, lastCountedAt: now)]
        try await db.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await store.createTally(.init(name: "pets", words: [.init(text: "dog")], reaction: "🐶"), for: 1)
            try await store.resetTally("js", for: 1)
            try await store.resetTally("pets", for: 1)
            if prepared {
                _ = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            }

            let envelope = SyncEnvelope(events: [
                .counts(tally: "js", counts: counts), .counts(tally: "pets", counts: counts),
                .raads(user: 8, score: 10)
            ])
            #expect(try await store.applySync(envelope, guild: 1, channel: 2, message: 10, now: now) == [1])
            #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
            #expect(try await store.leaderboard("pets", for: 1).entries.isEmpty)
            #expect(try await store.raadsScore(for: 1, user: 8) == 10)
            #expect(try await store.syncCursor(guild: 1, channel: 2) == 10)
        }
        try await db.withSQL { sql in
            let missing = try await sql.query("SELECT 1 FROM sync_versions WHERE item = 'counts:pets'")
            let valid = try await sql.query("""
                SELECT 1 FROM sync_versions WHERE item = 'counts:js' AND message = '10' AND position = 0
                """)
            #expect(missing.isEmpty)
            #expect(valid.count == 1)
        }
    }

    @Test("The source ID sets the inclusive 14-day cutoff independently of the 90-day dossier window")
    func cutoff() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let boundary = SyncRoleProtocol.firstID(at: now.addingTimeInterval(-14 * 86_400))
        let today = try GuildStore.day(at: now)
        try await db.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)
            try await store.applySync(.init(events: [
                .dossier(user: 8, enlisted: now, days: nil),
                .count(tally: "js", user: 8, message: boundary - 1, at: now),
                .count(tally: "js", user: 8, message: boundary, at: now),
                .record(user: 8, message: boundary - 1, day: today, totals: .init(messages: 1)),
                .record(user: 8, message: boundary, day: today - 89, totals: .init(messages: 1)),
                .record(user: 8, message: boundary + 1, day: today - 90, totals: .init(messages: 2)),
                .record(user: 8, message: boundary + 2, day: today + 1, totals: .init(messages: 2)),
            ]), guild: 1, channel: 2, message: 1, now: now)
            let data = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(data.tallies?["js"]?[8]?.total == 1)
            #expect(data.dossiers?[8]?.days == [today - 89: .init(messages: 1)])
        }
    }
}
