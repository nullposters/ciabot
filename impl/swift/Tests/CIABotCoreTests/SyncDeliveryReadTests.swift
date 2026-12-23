import Foundation
import Testing
@testable import CIABotCore

private actor SyncDeliveryReadRecorder: StoreDatabase {
    let database: any StoreDatabase
    private var readBindings = [Int]()

    init(_ database: any StoreDatabase) { self.database = database }

    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        if sql.hasPrefix("SELECT ") { readBindings.append(values.count) }
        return try await database.query(sql, values)
    }

    func takeReadBindings() -> [Int] {
        defer { readBindings.removeAll() }
        return readBindings
    }

    func begin(writing: Bool) async throws { try await database.begin(writing: writing) }
    func commit() async throws { try await database.commit() }
    func rollback() async throws { try await database.rollback() }
    func close() async throws { try await database.close() }
}

@Test func sqliteSyncDeliveryReadsInBatches() async throws {
    try await verifySyncDeliveryReadsInBatches(SQLiteStoreDatabase.open(path: ":memory:"))
}

extension PostgresIntegrationTests {
    @Test func postgresSyncDeliveryReadsInBatches() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            try await verifySyncDeliveryReadsInBatches(PostgreSQLDatabase.open(location, schema: schema))
        }
    }
}

private func verifySyncDeliveryReadsInBatches(_ database: any StoreDatabase) async throws {
    let recorder = SyncDeliveryReadRecorder(database)
    let contract = StoreContract { GuildStore(database: recorder) }
    let guild = UInt64.max
    let now = Date(timeIntervalSince1970: 1_700_000_000.625)
    let day = try GuildStore.day(at: now)
    let users: ClosedRange<UInt64> = 1...5_000
    let days: [Int: DossierTotals] = [day - 89: .init(messages: 1), day + 1: .init(messages: 2)]
    let dossiers = Dictionary(uniqueKeysWithValues: users.map { user in
        var imported = user == 1 ? [:] : days
        imported[day - 90] = .init(messages: 3)
        return (user, DossierSnapshot(enlistedAt: now, days: imported))
    })
    let scores = Dictionary(uniqueKeysWithValues: users.map { ($0, 42) })

    try await contract.withStore { store in
        try await store.observe(guild)
        try await store.observe(2)
        try await store.setRaadsScore(5, for: 2, user: 1)
        try await store.setRaadsScore(5, for: guild, user: 5_001)
        try await store.startSync(guild: guild, channel: 3, startingAfter: 0, now: { now })
        _ = try await store.importActivity(.init(dossiers: dossiers, raads: scores), for: guild,
                                           now: now.addingTimeInterval(-86_400), apply: true)
        _ = await recorder.takeReadBindings()

        let delivery = try await store.prepareSyncDelivery(guild: guild, now: now, push: true)
        let reads = await recorder.takeReadBindings()
        #expect(reads.count <= 80)
        #expect(reads.allSatisfy { $0 <= 999 })
        try #require(delivery.batches.count == 10)
        var sentDossiers = [UInt64: DossierSnapshot]()
        var sentScores = [UInt64: Int]()
        for batch in delivery.batches {
            let envelope = try #require(SyncEnvelope.decode(batch.data, guild: guild))
            try #require(envelope.events.count == 1_000)
            for event in envelope.events {
                switch event {
                case let .dossier(user, enlisted?, days?): sentDossiers[user] = .init(enlistedAt: enlisted, days: days)
                case let .raads(user, score?): sentScores[user] = score
                default: Issue.record("Unexpected event in the imported delivery")
                }
            }
        }
        let expected = Dictionary(uniqueKeysWithValues: users.map {
            ($0, DossierSnapshot(enlistedAt: now, days: $0 == 1 ? [:] : days))
        })
        #expect(sentDossiers == expected)
        #expect(sentScores == scores)

        let snapshot = try #require(delivery.snapshot)
        let pushed = try #require(SyncEnvelope.decode(snapshot, guild: guild))
        guard case .state(_, let data)? = pushed.events.first else {
            Issue.record("Missing push snapshot")
            return
        }
        #expect(data.dossiers == expected.mapValues {
            DossierSnapshot(enlistedAt: $0.enlistedAt, days: $0.days.filter { $0.key <= day })
        })
        #expect(data.raads == scores.merging([5_001: 5]) { current, _ in current })

        for batch in delivery.batches.prefix(5) { await store.acknowledgeSync(batch) }
        let scoreBatch = delivery.batches[5]
        let original = try #require(SyncEnvelope.decode(scoreBatch.data, guild: guild))
        let scoreUsers = original.events.compactMap { event -> UInt64? in
            if case .raads(let user, _) = event { return user }
            return nil
        }
        let removed = try #require(scoreUsers.first)
        let updated = Dictionary(uniqueKeysWithValues: scoreUsers.dropFirst().map { ($0, 240) })
        try #require(try await store.forgetRaadsScore(for: guild, user: removed))
        _ = try await store.importActivity(.init(raads: updated), for: guild, now: now, apply: true)
        _ = await recorder.takeReadBindings()
        let refreshed = try #require(try await store.syncUploadData(for: scoreBatch, uncertain: false))
        let refreshReads = await recorder.takeReadBindings()
        #expect(refreshReads.count <= 5)
        #expect(refreshReads.allSatisfy { $0 <= 999 })
        let envelope = try #require(SyncEnvelope.decode(refreshed, guild: guild))
        try #require(envelope.events.count == scoreUsers.count)
        for (event, user) in zip(envelope.events, scoreUsers) {
            guard case let .raads(actualUser, score) = event else {
                Issue.record("Unexpected event in the revised score batch")
                continue
            }
            #expect(actualUser == user && score == updated[user])
        }
    }
}
