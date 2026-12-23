import Foundation
import Testing
@testable import CIABotCore

/// Complete the transaction on the server, then lose the reply on the way to the store.
private actor LostCommitReply: StoreDatabase {
    let database: any StoreDatabase
    private var nextOutcome: Bool?

    init(_ database: any StoreDatabase) { self.database = database }

    func loseNextReply(committed: Bool) { nextOutcome = committed }

    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        try await database.query(sql, values)
    }

    func begin(writing: Bool) async throws { try await database.begin(writing: writing) }
    func rollback() async throws { try await database.rollback() }
    func close() async throws { try await database.close() }

    func commit() async throws {
        guard let committed = nextOutcome else { return try await database.commit() }
        nextOutcome = nil
        if committed { try await database.commit() }
        else { try await database.rollback() }
        throw PostgreSQLStoreError.uncertainCommit
    }
}

extension PostgresIntegrationTests {
    @Test("Lost commit replies cannot leak records from a withdrawn dossier",
          arguments: [false, true], [false, true])
    func lostWithdrawalReply(committed: Bool, prepared: Bool) async throws {
        try await PostgreSQLTestSchema.withSchema { location, schema, _ in
            let backend = try await PostgreSQLDatabase.open(location, schema: schema)
            let fault = LostCommitReply(backend)
            let now = Date(timeIntervalSince1970: 1_800_000_000)
            let source = SyncRoleProtocol.firstID(at: now)
            try await StoreContract { GuildStore(database: fault) }.withStore { store in
                try await store.observe(1)
                try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
                try await store.enlist(for: 1, user: 8, at: now) { _ in true }
                try await store.startSync(guild: 1, channel: 2, startingAfter: 100, now: { now })
                let old = try #require(try await store.enlistment(for: 1, user: 8))
                try #require(try await store.recordDossier(old, at: now, channel: 7, replyAuthor: nil,
                    redacted: false, scored: false, interest: nil, messageID: source) { _ in true })
                let frozen = prepared ? try await store.prepareSyncDelivery(guild: 1, now: now) : nil
                let withdrawal = SyncEnvelope(events: [
                    .dossier(user: 8, enlisted: nil, days: nil),
                    .dossier(user: 8, enlisted: now, days: nil)
                ])
                await fault.loseNextReply(committed: committed)
                do {
                    try await store.applySync(withdrawal, guild: 1, channel: 2, message: 101, now: now)
                    #expect(committed)
                } catch GuildStore.StoreError.uncertainWrite {}
                let delivery: SyncDelivery
                if let frozen {
                    // A sender that already has a batch can bypass the usual cursor lookup.
                    // A second ambiguous reply must leave recovery pending.
                    let first = try #require(frozen.batches.first)
                    await fault.loseNextReply(committed: true)
                    await #expect(throws: PostgreSQLStoreError.uncertainCommit) {
                        try await store.syncUploadData(for: first, uncertain: false)
                    }
                    delivery = frozen
                } else {
                    delivery = try await store.prepareSyncDelivery(guild: 1, now: now)
                }
                var records = [UInt64]()
                for batch in delivery.batches {
                    if let data = try await store.syncUploadData(for: batch, uncertain: false) {
                        let envelope = try #require(SyncEnvelope.decode(data, guild: 1))
                        for case .record(_, let message, _, _) in envelope.events { records.append(message) }
                    }
                    await store.acknowledgeSync(batch)
                }
                #expect(records == (committed ? [] : [source]))
                #expect(try await store.syncCursor(guild: 1, channel: 2) == (committed ? 101 : 100))
                #expect(try await store.dossier(for: 1, user: 8, now: now)?.days.isEmpty == committed)
            }
        }
    }
}
