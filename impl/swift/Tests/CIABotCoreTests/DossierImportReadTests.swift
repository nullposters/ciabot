import Foundation
import Testing
@testable import CIABotCore

private actor DossierReadRecorder: StoreDatabase {
    struct Read: Sendable {
        let users: [String]
        let bytes: Int
    }

    private let database: any StoreDatabase
    private var reads = [Read]()

    init(_ database: any StoreDatabase) {
        self.database = database
    }

    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        let rows = try await database.query(sql, values)
        let totals = rows.compactMap { $0.column("totals")?.string }
        if !totals.isEmpty {
            reads.append(.init(users: rows.compactMap { $0.column("user_id")?.string },
                               bytes: totals.reduce(0) { $0 + $1.utf8.count }))
        }
        return rows
    }

    func takeReads() -> [Read] {
        defer { reads.removeAll() }
        return reads
    }

    func begin(writing: Bool) async throws { try await database.begin(writing: writing) }
    func commit() async throws { try await database.commit() }
    func rollback() async throws { try await database.rollback() }
    func close() async throws { try await database.close() }
}

@Test func sqliteDossierImportReadPages() async throws {
    try await verifyDossierImportReadPages(SQLiteStoreDatabase.open(path: ":memory:"))
}

extension PostgresIntegrationTests {
    @Test func postgresDossierImportReadPages() async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            try await verifyDossierImportReadPages(PostgreSQLDatabase.open(location, schema: schema))
        }
    }
}

private func verifyDossierImportReadPages(_ database: any StoreDatabase) async throws {
    let recorder = DossierReadRecorder(database)
    let contract = StoreContract { GuildStore(database: recorder) }
    let guild = UInt64.max
    let now = Date(timeIntervalSince1970: 1_700_000_000.625)
    let day = try GuildStore.day(at: now)
    let enlistedAt = now.addingTimeInterval(-91 * 86_400)
    let large = DossierTotals(messages: 1, interests: [String(repeating: "a", count: 600 * 1024): 1])
    let oversized = DossierTotals(messages: 1, interests: [String(repeating: "b", count: 1100 * 1024): 1])
    let small = DossierTotals(messages: 2)
    let older = DossierSnapshot(enlistedAt: enlistedAt, days: [day - 1: large])
    let expired = DossierSnapshot(enlistedAt: enlistedAt, days: [day - 90: large])
    let active = DossierSnapshot(enlistedAt: enlistedAt, days: [day: large])
    let empty = DossierSnapshot(enlistedAt: enlistedAt, days: [:])
    let replacement = DossierSnapshot(enlistedAt: enlistedAt, days: [day: small])
    let huge = DossierSnapshot(enlistedAt: enlistedAt, days: [day: oversized])
    let baseline: [UInt64: DossierSnapshot] = [1: active, 2: active, 3: active, 4: active, 5: older, 6: huge, 7: expired]
    let mixed = ActivityDataFile(dossiers: [1: active, 2: active, 3: replacement, 4: empty, 5: replacement, 6: huge, 7: empty])

    try await contract.withStore { store in
        try await store.observe(guild)
        _ = try await store.importActivity(.init(dossiers: baseline), for: guild,
                                           now: now.addingTimeInterval(-86_400), apply: true)
        // Equivalent totals may have a different stored JSON representation.
        try await recorder.query("UPDATE dossier_days SET totals = ' ' || totals WHERE user_id = '1'")
        _ = await recorder.takeReads()

        let clear = ActivityDataFile(dossiers: baseline.mapValues { _ in empty })
        let clearPreview = try await store.importActivity(clear, for: guild, now: now, apply: false)
        #expect(clearPreview.changes.count == baseline.count)
        #expect(clearPreview.changes.allSatisfy { $0.contains("1 stored days") })
        #expect(await recorder.takeReads().isEmpty)

        let originalConsent = try await #require(store.enlistment(for: guild, user: 3))
        let unchangedConsent = try await #require(store.enlistment(for: guild, user: 1))
        let preview = try await store.importActivity(mixed, for: guild, now: now, apply: false)
        #expect(preview.changes.count == 4)
        let reads = await recorder.takeReads()
        #expect(reads.flatMap(\.users).sorted() == ["1", "2", "3", "6"])
        #expect(reads.count == 4)
        #expect(reads.filter { $0.bytes > 1024 * 1024 }.map(\.users) == [["6"]])
        #expect(try await store.enlistment(for: guild, user: 3) == originalConsent)

        let applied = try await store.importActivity(mixed, for: guild, now: now, apply: true)
        #expect(applied.changes == preview.changes)
        #expect(try await store.enlistment(for: guild, user: 3) != originalConsent)
        #expect(try await store.enlistment(for: guild, user: 1) == unchangedConsent)
        let repeated = try await store.importActivity(mixed, for: guild, now: now, apply: false)
        #expect(!repeated.changed)
    }
}
