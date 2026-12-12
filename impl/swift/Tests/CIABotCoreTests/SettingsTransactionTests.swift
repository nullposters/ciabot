import Foundation
import Testing
@testable import CIABotCore

@Suite struct SettingsTransactionTests {
    private let inventory = GuildInventory(channels: [], roles: [], stickers: [])

    private func importFile(names: [String], enabled: Bool) throws -> SettingsImport {
        let tallies = names.map { name in
            #"{name = "\#(name)", reaction = "👀", words = {word = ["\#(name)"]}}"#
        }.joined(separator: ", ")
        return try SettingsImport(Data("format = 1\nenabled = \(enabled)\ntallies = [\(tallies)]".utf8))
    }

    @Test func confirmAndConcurrentCreditsKeepTheLatestState() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let now = Date(timeIntervalSince1970: 1_765_000_000)
        let guild: UInt64 = 781
        let first = try importFile(names: ["mint", "js"], enabled: false)
        let reorder = try importFile(names: ["js", "mint"], enabled: true)
        try await db.withStore { moderator in
            try await moderator.observe(guild)
            try await moderator.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await moderator.enlist(for: guild, user: 33, at: now, eligible: { _ in true })
            let token = try await #require(moderator.enlistment(for: guild, user: 33))
            try await moderator.recordDossier(token, at: now, channel: 4, replyAuthor: 5, redacted: true,
                                             scored: false, interest: nil, eligible: { _ in true })
            _ = try await first.process(store: moderator, guild: guild, inventory: inventory, apply: false)
            try await db.withStore { gateway in
                try await gateway.updateSettings(for: guild) { $0.pausedForever = true; $0.bypassPrefix = "x" }
                try await gateway.recordMatch("js", for: guild, originalAuthorID: 33, at: now)
                async let credits: Void = {
                    for index in 1...24 {
                        try await gateway.recordMatch("js", for: guild, originalAuthorID: 33, at: now.addingTimeInterval(Double(index)))
                    }
                }()
                for index in 0..<9 {
                    let edit = index.isMultiple(of: 2) ? first : reorder
                    _ = try await edit.process(store: moderator, guild: guild, inventory: inventory, apply: true)
                }
                try await credits
            }
        }
        try await db.withStore { store in
            let saved = try await store.settings(for: guild)
            #expect(!saved.enabled && saved.pausedForever && saved.bypassPrefix == "x")
            #expect(try await store.tallies(for: guild).all.map(\.name) == ["mint", "js"])
            #expect(try await store.rankedCandidates("js", for: guild).entries.first?.count == 25)
            let person = try await #require(store.dossier(for: guild, user: 33, now: now))
            #expect(person.enlistedAt == now && person.days.values.first?.redactions == 1)
        }
    }

    @Test func failedDefinitionInsertRestoresDeletedTallyCountsAndEarlierChanges() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let guild: UInt64 = 83
        let now = Date(timeIntervalSince1970: 1_765_000_101)
        let initial = try importFile(names: ["remove", "js"], enabled: true)
        let replacement = try importFile(names: ["first", "js", "reject"], enabled: false)
        try await db.withStore { store in
            try await store.observe(guild)
            _ = try await initial.process(store: store, guild: guild, inventory: inventory, apply: true)
            for name in ["remove", "js"] { try await store.recordMatch(name, for: guild, originalAuthorID: 7, at: now) }
            try await store.updateSettings(for: guild) { $0.pausedUntil = now.addingTimeInterval(900); $0.dossiersEnabled = true }
            try await store.enlist(for: guild, user: 7, at: now, eligible: { _ in true })
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    CREATE TRIGGER reject_redundant_write BEFORE UPDATE ON guilds
                    BEGIN SELECT RAISE(ABORT, 'no-op wrote settings'); END
                    """)
                let noChanges = try await initial.process(store: store, guild: guild, inventory: inventory, apply: true)
                #expect(noChanges.changes.isEmpty)
                _ = try await sql.query("DROP TRIGGER reject_redundant_write")
                _ = try await sql.query("""
                    CREATE TRIGGER reject_definition BEFORE INSERT ON tallies WHEN NEW.name = 'reject'
                    BEGIN SELECT RAISE(ABORT, 'simulated definition write failure'); END
                    """)
                await #expect(throws: (any Error).self) {
                    try await replacement.process(store: store, guild: guild, inventory: inventory, apply: true)
                }
            }
        }
        try await db.withStore { store in
            let settings = try await store.settings(for: guild)
            #expect(settings.enabled && settings.pausedUntil == now.addingTimeInterval(900))
            #expect(try await store.tallies(for: guild).all.map(\.name) == ["remove", "js"])
            for name in ["remove", "js"] { #expect(try await store.rankedCandidates(name, for: guild).entries.first?.count == 1) }
            #expect(try await store.enlistedCount(for: guild) == 1)
        }
    }
}
