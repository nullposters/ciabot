import Foundation
import SQLiteNIO
import Testing

@testable import CIABotCore

private let discordTimestamp = Date(timeIntervalSince1970: 1_700_000_000.625)

private func storedTally(_ name: String, header: String = "", cooldown: Int = 0) throws -> TallyDefinition {
    try TallyDefinition(
        name: name, words: [MatchTerm(text: "coffee", mode: .substring)], reaction: "🇧🇦🇩",
        header: header, cooldownSeconds: cooldown, skipURLs: true
    )
}

@Test("Simultaneous matches through two handles apply cooldown and increment atomically", arguments: [0, 60])
private func concurrentStoredCounts(cooldown: Int) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    let guild = UInt64.max
    let author = UInt64.max - 1
    try await database.withStore { first in
        try await first.observe(guild)
        try await first.createTally(storedTally("coffee", cooldown: cooldown), for: guild)
        try await database.withStore { second in
            let counts = try await withThrowingTaskGroup(of: TallyCount?.self) { group in
                for i in 0..<12 {
                    let handle = i.isMultiple(of: 2) ? first : second
                    group.addTask {
                        let match = try await handle.recordMatch("coffee", for: guild, originalAuthorID: author, at: discordTimestamp)
                        #expect(match.reaction.reactions == ["🇧", "🇦", "🇩"])
                        return match.count
                    }
                }
                var results: [TallyCount] = []
                for try await count in group {
                    if let count { results.append(count) }
                }
                return results
            }
            let expected = cooldown == 0 ? (1...12).map(UInt64.init) : [1]
            #expect(counts.map(\.total).sorted() == expected)
            #expect(counts.allSatisfy { $0.lastCountedAt == discordTimestamp })
        }
    }
    try await database.withStore { reopened in
        let board = try await reopened.leaderboard("coffee", for: guild)
        #expect(board.entries.map(\.userID) == [author])
        #expect(board.entries.map(\.count) == [cooldown == 0 ? 12 : 1])
        if cooldown > 0 {
            let tooEarly = try await reopened.recordMatch(
                "coffee", for: guild, originalAuthorID: author, at: discordTimestamp.addingTimeInterval(59.999)
            )
            #expect(tooEarly.count == nil)
            #expect(tooEarly.reaction.reactions == ["🇧", "🇦", "🇩"])
            let boundary = discordTimestamp.addingTimeInterval(60)
            let counted = try await reopened.recordMatch("coffee", for: guild, originalAuthorID: author, at: boundary)
            #expect(counted.count == TallyCount(total: 2, lastCountedAt: boundary))
        }
    }
}

@Test("Stored leaderboards isolate guilds and tallies and resolve both ties before taking ten")
private func rankedStoredCounts() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        for guild: UInt64 in [31, 32] {
            try await store.observe(guild)
            try await store.createTally(storedTally("fans", header: "**Fans**"), for: guild)
        }
        let scores: [(user: UInt64, count: Int, last: TimeInterval)] = [
            (13, 5, 7), (12, 3, 0.125), (.max, 3, 0.25), (10, 3, 0.25), (2, 3, 0.25),
            (9, 1, 0), (8, 1, 0), (7, 1, 0), (6, 1, 0), (5, 1, 0), (4, 1, 0), (3, 1, 0), (1, 1, 0),
        ]
        for score in scores {
            for _ in 0..<score.count {
                _ = try await store.recordMatch(
                    "fans", for: 31, originalAuthorID: score.user, at: discordTimestamp.addingTimeInterval(score.last)
                )
            }
        }
        // The same user and tally name in another guild, and another tally in the same guild.
        _ = try await store.recordMatch("fans", for: 32, originalAuthorID: 2, at: discordTimestamp)
        _ = try await store.recordMatch("js", for: 31, originalAuthorID: 2, at: discordTimestamp)
    }
    try await database.withStore { reopened in
        let board = try await reopened.leaderboard("fans", for: 31)
        #expect(board.header == "**Fans**")
        #expect(board.entries.map(\.userID) == [13, 12, 2, 10, .max, 1, 3, 4, 5, 6])
        #expect(board.entries.map(\.count) == [5, 3, 3, 3, 3, 1, 1, 1, 1, 1])
        for (guild, name) in [(UInt64(32), "fans"), (31, "js")] {
            let isolated = try await reopened.leaderboard(name, for: guild)
            #expect(isolated.entries.map(\.userID) == [2])
            #expect(isolated.entries.map(\.count) == [1])
        }
    }
}

@Test("Reset preserves the stored definition and clears its counts and running cooldowns")
private func resetStoredTally() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        let tally = try storedTally("coffee", header: "Coffee club", cooldown: 30)
        for guild: UInt64 in [51, 52] {
            try await store.observe(guild)
            try await store.createTally(tally, for: guild)
            for user: UInt64 in [8, 9] {
                _ = try await store.recordMatch("coffee", for: guild, originalAuthorID: user, at: discordTimestamp)
            }
        }
        _ = try await store.recordMatch("js", for: 51, originalAuthorID: 8, at: discordTimestamp)
        try await store.resetTally("coffee", for: 51)
    }
    try await database.withStore { reopened in
        let tallies = try await reopened.tallies(for: 51)
        #expect(tallies.all.map(\.name) == ["js", "coffee"])
        let tally = try #require(tallies.all.last)
        #expect(tally.header == "Coffee club")
        #expect(tally.cooldownSeconds == 30)
        #expect(tally.skipURLs)
        #expect(tally.words.map(\.text) == ["coffee"])
        #expect(tally.words.map(\.mode) == [.substring])
        #expect(tally.reaction.reactions == ["🇧", "🇦", "🇩"])
        let empty = try await reopened.leaderboard("coffee", for: 51)
        #expect(empty.content == "Coffee club\nNobody yet.")
        let restarted = try await reopened.recordMatch("coffee", for: 51, originalAuthorID: 8, at: discordTimestamp)
        #expect(restarted.count?.total == 1)
        let otherGuild = try await reopened.leaderboard("coffee", for: 52)
        let otherTally = try await reopened.leaderboard("js", for: 51)
        #expect(otherGuild.entries.map(\.userID) == [8, 9])
        #expect(otherTally.entries.map(\.userID) == [8])
    }
}

@Test("Deleting the seeded tally survives re-observation and recreation starts without its old counts")
private func deleteAndRecreateStoredTally() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        for guild: UInt64 in [11, 12] {
            try await store.observe(guild)
            _ = try await store.recordMatch("js", for: guild, originalAuthorID: 8, at: discordTimestamp)
        }
        try await store.deleteTally("js", for: 11)
    }
    try await database.withStore { reopened in
        try await reopened.observe(11)
        let existing = try await reopened.tallies(for: 11)
        #expect(existing.all.isEmpty)
        try await reopened.observe(13)
        let fresh = try await reopened.tallies(for: 13)
        #expect(fresh.all.map(\.name) == ["js"])
        let otherGuild = try await reopened.leaderboard("js", for: 12)
        #expect(otherGuild.entries.map(\.count) == [1])
        try await reopened.createTally(storedTally("js", header: "Recreated"), for: 11)
        let recreated = try await reopened.leaderboard("js", for: 11)
        #expect(recreated.entries.isEmpty)
        #expect(recreated.header == "Recreated")
        let match = try await reopened.recordMatch("js", for: 11, originalAuthorID: 8, at: discordTimestamp)
        #expect(match.count?.total == 1)
    }
}

@Test("Concurrent definition edits retain every word and keep existing counts and configuration order")
private func editLatestStoredTally() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { first in
        try await first.observe(14)
        try await first.createTally(storedTally("edit"), for: 14)
        try await first.createTally(storedTally("other"), for: 14)
        _ = try await first.recordMatch("edit", for: 14, originalAuthorID: 15, at: discordTimestamp)
        try await database.withStore { second in
            let sizes = try await withThrowingTaskGroup(of: Int.self) { group in
                for index in 1...8 {
                    let handle = index.isMultiple(of: 2) ? first : second
                    group.addTask {
                        let edited = try await handle.updateTally("edit", for: 14) { current in
                            try TallyDefinition(
                                name: current.name, words: current.words + [MatchTerm(text: "extra\(index)")],
                                reaction: current.reaction.stored, header: "Updated", cooldownSeconds: 90, skipURLs: true
                            )
                        }
                        return edited.words.count
                    }
                }
                var sizes: [Int] = []
                for try await size in group { sizes.append(size) }
                return sizes.sorted()
            }
            #expect(sizes == Array(2...9))
        }
    }
    try await database.withStore { reopened in
        let definitions = try await reopened.tallies(for: 14)
        #expect(definitions.all.map(\.name) == ["js", "edit", "other"])
        let edited = try #require(definitions.all.first { $0.name == "edit" })
        #expect(Set(edited.words.map(\.text)) == Set(["coffee"] + (1...8).map { "extra\($0)" }))
        let board = try await reopened.leaderboard("edit", for: 14)
        #expect(board.header == "Updated")
        #expect(board.entries.map(\.count) == [1])
        let suppressed = try await reopened.recordMatch("edit", for: 14, originalAuthorID: 15, at: discordTimestamp)
        #expect(suppressed.count == nil)
    }
}

@Test("Invalid definition edits, renames, duplicates and a twenty-sixth tally leave stored tallies intact")
private func rejectStoredTallyChanges() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        try await store.observe(90)
        _ = try await store.recordMatch("js", for: 90, originalAuthorID: 8, at: discordTimestamp)
        await #expect(throws: TallyDefinition.ValidationError.invalidWordCount) {
            try await store.updateTally("js", for: 90) { current in
                try TallyDefinition(name: current.name, words: [], reaction: current.reaction.stored)
            }
        }
        await #expect(throws: GuildStore.StoreError.cannotRenameTally) {
            try await store.updateTally("js", for: 90) { _ in try storedTally("renamed") }
        }
        let duplicate = try storedTally("js", header: "Duplicate")
        await #expect(throws: TallyDefinitions.ValidationError.duplicateName("js")) {
            try await store.createTally(duplicate, for: 90)
        }
        for index in 1...24 { try await store.createTally(storedTally("t\(index)"), for: 90) }
        let extra = try storedTally("extra")
        await #expect(throws: TallyDefinitions.ValidationError.tooManyTallies) {
            try await store.createTally(extra, for: 90)
        }
    }
    try await database.withStore { reopened in
        let definitions = try await reopened.tallies(for: 90)
        #expect(definitions.all.map(\.name) == ["js"] + (1...24).map { "t\($0)" })
        let board = try await reopened.leaderboard("js", for: 90)
        #expect(board.header == "Biggest JS enjoyers")
        #expect(board.entries.map(\.count) == [1])
    }
}

@Test("A full-width stored counter respects cooldown, rejects overflow, and retains its last counted time")
private func fullWidthStoredCounts() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        try await store.observe(64)
        try await store.createTally(storedTally("full", cooldown: 60), for: 64)
    }
    try await database.withSQL { connection in
        let totals: [UInt64] = [.max, .max - 1, 10, 9]
        for (user, total) in totals.enumerated() {
            _ = try await connection.query("""
                INSERT INTO tally_counts (guild_id, tally_name, author_id, total, last_counted_at)
                VALUES ('64', 'full', ?, ?, ?)
                """, [.text(String(user + 1)), .text(String(total)), .float(discordTimestamp.timeIntervalSinceReferenceDate)])
        }
    }
    try await database.withStore { store in
        let board = try await store.leaderboard("full", for: 64)
        #expect(board.entries.map(\.count) == [UInt64.max, .max - 1, 10, 9])
        let cooling = try await store.recordMatch("full", for: 64, originalAuthorID: 1, at: discordTimestamp)
        #expect(cooling.count == nil)
        #expect(cooling.reaction.reactions == ["🇧", "🇦", "🇩"])
        let expiry = discordTimestamp.addingTimeInterval(60)
        await #expect(throws: TallyCountUpdate.CountError.overflow) {
            try await store.recordMatch("full", for: 64, originalAuthorID: 1, at: expiry)
        }
        let lastIncrement = try await store.recordMatch("full", for: 64, originalAuthorID: 2, at: expiry)
        #expect(lastIncrement.count == TallyCount(total: .max, lastCountedAt: expiry))
    }
    try await database.withStore { reopened in
        let board = try await reopened.leaderboard("full", for: 64)
        #expect(board.entries.map(\.userID) == [1, 2, 3, 4])
        #expect(board.entries.map(\.count) == [UInt64.max, .max, 10, 9])
        await #expect(throws: TallyCountUpdate.CountError.overflow) {
            try await reopened.recordMatch("full", for: 64, originalAuthorID: 1, at: discordTimestamp.addingTimeInterval(60))
        }
    }
}
