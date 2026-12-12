import Foundation
import Testing
@testable import CIABotCore

@Suite struct DossierStoreTests {
    @Test func recordReopenPruneAndForget() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let midnight = Date(timeIntervalSince1970: 20_000 * 86_400)
        try await db.withStore { store in
            for guild: UInt64 in [31, 32] {
                let initial = try await store.observe(guild)
                #expect(!initial.dossiersEnabled && initial.dossierInterests.isEmpty)
                #expect(try await !store.enlist(for: guild, user: 3, at: midnight, eligible: { _ in true }))
                try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
                #expect(try await store.enlist(for: guild, user: 3, at: midnight, eligible: { _ in true }))
                #expect(try await !store.enlist(for: guild, user: 3, at: midnight, eligible: { _ in true }))
                let token = try await #require(store.enlistment(for: guild, user: 3))
                for stamp in [midnight.addingTimeInterval(-1), midnight] {
                    try await store.recordDossier(token, at: stamp, channel: 4, replyAuthor: 8,
                                                  redacted: true, scored: true, interest: "rainbows", eligible: { _ in true })
                }
                let day = try await #require(store.dossier(for: guild, user: 3, now: midnight)?.days[19_999])
                #expect(day.messages == 1 && day.hours[23] == 1 && day.redactions == 1 && day.scored == 1)
                #expect(day.interests == ["rainbows": 1] && day.channels == ["4": 1] && day.replies == ["8": 1])
                try await store.updateSettings(for: guild) { $0.dossiersEnabled = false }
            }
        }
        let lastDay = midnight.addingTimeInterval(89 * 86_400)
        try await db.withStore { store in
            // The scheduler prunes on startup without any messages, then waits for its next clock tick.
            await store.runDossierPruning(now: { lastDay }, sleep: { throw CancellationError() },
                                          onError: { Issue.record("Pruning failed: \($0)") })
            for guild: UInt64 in [31, 32] {
                let after = try await #require(store.dossier(for: guild, user: 3, now: midnight))
                #expect(Set(after.days.keys) == [20_000])
                #expect(after.days[20_000]?.hours[0] == 1)
            }
            try await store.pruneDossiers(now: lastDay.addingTimeInterval(86_400))
            #expect(try await store.enlistedCount(for: 32) == 1)
            let empty = try await #require(store.dossier(for: 32, user: 3, now: midnight))
            #expect(empty.days.isEmpty)
            let stale = try await #require(store.enlistment(for: 31, user: 3))
            #expect(try await store.forget(for: 31, user: 3))
            #expect(try await !store.forget(for: 31, user: 3))
            try await store.updateSettings(for: 31) { $0.dossiersEnabled = true }
            #expect(try await store.enlist(for: 31, user: 3, at: midnight, eligible: { _ in true }))
            #expect(try await !store.recordDossier(stale, at: midnight, channel: 9, replyAuthor: nil,
                                                   redacted: false, scored: false, interest: nil, eligible: { _ in true }))
            let current = try await #require(store.enlistment(for: 31, user: 3))
            #expect(current != stale)
            #expect(try await !store.recordDossier(current, at: midnight, channel: 9, replyAuthor: nil,
                                                   redacted: false, scored: false, interest: nil, eligible: { _ in false }))
            #expect(try await store.enlistedCount(for: 31) == 1)
        }
    }
}
