import Foundation
import Testing
@testable import CIABotCore

private enum OversizedSyncChange: CaseIterable { case settings, dossier }

@Test("An oversized sync event leaves a later score deletion deliverable", arguments: OversizedSyncChange.allCases)
private func oversizedSyncChange(_ change: OversizedSyncChange) async throws {
    let now = Date(timeIntervalSince1970: 1_800_000_000)
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        try await store.observe(1)
        try await store.setRaadsScore(12, for: 1, user: 7)
        try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })

        let warning: String
        switch change {
        case .settings:
            // Omit the separator spaces that the full export adds to this near-limit array.
            let word = String(repeating: "🦆", count: 96)
            let words = (100..<771).map { "\"\(word)\($0)\"" }.joined(separator: ",")
            let compact = Data("format=1\nwords={word=[\(words)]}\n".utf8)
            try #require(compact.count < SettingsFile.limit)
            let imported = try await SettingsImport(compact).process(store: store, guild: 1, checking: nil, apply: true)
            #expect(!imported.changes.isEmpty)
            let refusal = try await #require(throws: TransferError.self) { try await SettingsFile.export(store: store, guild: 1) }
            #expect(refusal.description.contains("The limit is \(SettingsFile.limit)"))
            warning = "Sync skipped settings."
        case .dossier:
            let interest = String(repeating: "x", count: ActivityDataFile.maxBytes)
            let totals = DossierTotals(messages: 1, interests: [interest: 1])
            let event = SyncEvent.record(user: 8, message: SyncRoleProtocol.firstID(at: now), day: 1, totals: totals)
            try await store.transaction { await store.stage(.delta(event), guild: 1) }
            warning = "Sync skipped a dossier event over 8 MiB."
        }

        #expect(try await store.forgetRaadsScore(for: 1, user: 7))
        let (warnings, report) = AsyncStream<String>.makeStream()
        let pass = try await store.prepareSyncDelivery(guild: 1, now: now) { report.yield($0) }
        report.finish()
        var messages = [String]()
        for await message in warnings { messages.append(message) }
        #expect(messages.count == 1)
        #expect(messages.first?.hasPrefix(warning) == true)
        #expect(pass.batches.count == 1)
        let batch = try #require(pass.batches.first)
        #expect(batch.data == (try SyncEnvelope.encode(guild: 1, events: [.raads(user: 7, score: nil)])))
        await store.acknowledgeSync(batch)
        #expect(try await store.prepareSyncDelivery(guild: 1, now: now).batches.isEmpty)
    }
}
