import Foundation
import Testing
@testable import CIABotCore

@Suite struct SyncDeferredTallyTests {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var source: UInt64 { SyncRoleProtocol.firstID(at: now) }

    enum Change: CaseIterable {
        case replacement, clear, snapshot, snapshotOmission, definitionRemoval
    }

    @Test("Deferred tally totals honor replacements, clears and snapshots through restart", arguments: Change.allCases)
    func deferredTallyCounts(_ change: Change) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await verifyDeferredTallyCounts(change, on: StoreContract { try await GuildStore.open(settings: database.settings) })
    }

    func verifyDeferredTallyCounts(_ change: Change, on database: StoreContract) async throws {
        let pets = try TallyDefinition(name: "pets", words: [.init(text: "dog")], reaction: "🐶")
        let tallies = try TallyDefinitions(TallyDefinitions.defaults.all + [pets])
        let settings = String(decoding: try SettingsFile.encode(.defaults, tallies), as: UTF8.self)
        let earlier = SyncEvent.count(tally: "pets", user: 8, message: source, at: now)
        let later = SyncEvent.count(tally: "pets", user: 8, message: source + 1, at: now - 10)
        let capped = TallyCount(total: .max, lastCountedAt: now)
        let base: [UInt64: TallyCount] = [8: .init(total: 7, lastCountedAt: now), 9: capped]

        try await database.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await store.updateSettings(for: 1) { $0.dossiersEnabled.toggle() }
            #expect(try await store.applySync(.init(events: [.settings(settings), earlier]),
                                              guild: 1, channel: 2, message: 10, now: now).isEmpty)
            #expect(try await store.applySync(.init(events: [.counts(tally: "pets", counts: base)]),
                                              guild: 1, channel: 2, message: 12, now: now).isEmpty)

            let followup: SyncEnvelope
            var message: UInt64 = 13
            switch change {
            case .replacement:
                let overflow = SyncEvent.count(tally: "pets", user: 9, message: source + 2, at: now)
                #expect(try await store.applySync(.init(events: [overflow]), guild: 1, channel: 2, message: 13, now: now) == [0])
                let stale: [UInt64: TallyCount] = [8: .init(total: 99, lastCountedAt: now)]
                followup = .init(events: [.state(settings: settings, data: .init(tallies: ["pets": stale])),
                                          .counts(tally: "pets", counts: stale)])
                message = 11
            case .clear:
                followup = .init(events: [.counts(tally: "pets", counts: [:])])
            case .snapshot:
                let data = ActivityDataFile(tallies: ["pets": [8: .init(total: 10, lastCountedAt: now + 2)]])
                followup = .init(events: [.state(settings: settings, data: data)])
            case .snapshotOmission:
                followup = .init(events: [.state(settings: settings, data: .init())])
            case .definitionRemoval:
                let defaults = String(decoding: try SettingsFile.encode(.defaults, .defaults), as: UTF8.self)
                followup = .init(events: [.settings(defaults), .settings(settings)])
            }
            #expect(try await store.applySync(followup, guild: 1, channel: 2, message: message, now: now).isEmpty)
            #expect(try await store.applySync(.init(events: [earlier, later]),
                                              guild: 1, channel: 2, message: 14, now: now).isEmpty)
            #expect(try await store.tallies(for: 1).all.map(\.name) == ["js"])
        }

        let expected: [UInt64: TallyCount] = switch change {
        case .replacement: [8: .init(total: 8, lastCountedAt: now), 9: capped]
        case .snapshot: [8: .init(total: 11, lastCountedAt: now + 2)]
        case .clear, .snapshotOmission, .definitionRemoval: [8: .init(total: 1, lastCountedAt: now - 10)]
        }
        try await database.withStore { store in
            #expect(try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now }) == 14)
            try await store.createTally(pets, for: 1)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            let localSettings = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            await store.acknowledgeSync(batch, message: 15)
            #expect(try await store.applySync(localSettings, guild: 1, channel: 2, message: 15, now: now, isSelf: true).isEmpty)
            #expect(try await store.applySync(.init(events: [earlier, later]),
                                              guild: 1, channel: 2, message: 16, now: now).isEmpty)
            let data = try await store.activityData(for: 1, includeDossiers: false, now: now)
            #expect(data.tallies?["pets"] == expected)
        }
    }

    @Test("A deferred replacement lets an already posted local credit replay after restart")
    func deferredReplacementDisplacesLocalCredit() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await verifyDeferredReplacementDisplacesLocalCredit(on: StoreContract {
            try await GuildStore.open(settings: database.settings)
        })
    }

    func verifyDeferredReplacementDisplacesLocalCredit(on database: StoreContract) async throws {
        let posted = try await database.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 10, now: { now })
            let credit = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
            try #require(credit.count?.total == 1)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            let posted = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            await store.acknowledgeSync(batch, message: 12)
            try await store.deleteTally("js", for: 1)
            return posted
        }

        try await database.withStore { store in
            #expect(try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now }) == 10)
            let replacement = SyncEvent.counts(tally: "js", counts: [8: .init(total: 7, lastCountedAt: now - 1)])
            #expect(try await store.applySync(.init(events: [replacement]), guild: 1, channel: 2, message: 11, now: now).isEmpty)
            #expect(try await store.applySync(posted, guild: 1, channel: 2, message: 12, now: now, isSelf: true).isEmpty)
            let settings = String(decoding: try SettingsFile.encode(.defaults, .defaults), as: UTF8.self)
            try await store.applySync(.init(events: [.settings(settings)]), guild: 1, channel: 2, message: 13, now: now)
            try await store.applySync(posted, guild: 1, channel: 2, message: 14, now: now, isSelf: true)
            let data = try await store.activityData(for: 1, includeDossiers: false, now: now)
            #expect(data.tallies?["js"] == [8: .init(total: 8, lastCountedAt: now)])
        }
    }

    @Test("Upgrading SQLite preserves deferred credit totals and their deduplication receipts")
    func upgrade() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        let contract = StoreContract { try await GuildStore.open(settings: database.settings) }
        try await verifyDeferredTallyUpgrade(on: contract) {
            try await contract.withStore { store in
                try await store.transaction { try await simulateLegacyDeferredCredits(store.session.database) }
            }
        }
    }

    func verifyDeferredTallyUpgrade(on database: StoreContract, downgrade: () async throws -> Void) async throws {
        let pets = try TallyDefinition(name: "pets", words: [.init(text: "dog")], reaction: "🐶")
        let tallies = try TallyDefinitions(TallyDefinitions.defaults.all + [pets])
        let settings = String(decoding: try SettingsFile.encode(.defaults, tallies), as: UTF8.self)
        let first = SyncEvent.count(tally: "pets", user: 8, message: source, at: now)
        let second = SyncEvent.count(tally: "pets", user: 8, message: source + 1, at: now + 1)
        try await database.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await store.updateSettings(for: 1) { $0.dossiersEnabled.toggle() }
            try await store.applySync(.init(events: [.settings(settings), first, second]),
                                      guild: 1, channel: 2, message: 1, now: now)
        }
        try await downgrade()
        try await database.withStore { store in
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await store.applySync(.init(events: [first, second, .settings(settings)]),
                                      guild: 1, channel: 2, message: 2, now: now)
            let data = try await store.activityData(for: 1, includeDossiers: false, now: now)
            #expect(data.tallies?["pets"] == [8: .init(total: 2, lastCountedAt: now + 1)])
        }
    }

    func simulateLegacyDeferredCredits(_ sql: any StoreDatabase) async throws {
        try await sql.query("DROP TABLE sync_deferred_tally_counts")
        for (message, at) in [(source, now), (source + 1, now + 1)] {
            _ = try await sql.query("""
                UPDATE sync_seen SET pending_count_author = '8', pending_count_at = $1
                WHERE guild = '1' AND kind = 'count:pets' AND message = $2 AND pending_item IS NULL
                """, [.float(at.timeIntervalSinceReferenceDate), .id(message)])
        }
    }
}
