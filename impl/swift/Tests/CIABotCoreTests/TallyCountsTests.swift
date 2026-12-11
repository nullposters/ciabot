import Foundation
import Testing

@testable import CIABotCore

private func countedTally(
    _ name: String = "test", header: String = "", cooldownSeconds: Int = 0
) throws -> TallyDefinition {
    try TallyDefinition(
        name: name, words: [MatchTerm(text: "hello")], reaction: "🇧🇦🇩",
        header: header, cooldownSeconds: cooldownSeconds
    )
}

private let messageTime = Date(timeIntervalSince1970: 1_700_000_000.25)

@Test("Cooldown uses the Discord timestamp and a suppressed match still reacts")
private func cooldownBoundary() throws {
    let tally = try countedTally(cooldownSeconds: 60)
    func match(after seconds: TimeInterval) -> TallyCountUpdate {
        TallyCountUpdate(
            tally: tally, guildID: 10, originalAuthorID: 50,
            messageTimestamp: messageTime.addingTimeInterval(seconds)
        )
    }

    let firstMatch = match(after: 0)
    #expect(firstMatch.key == TallyCount.Key(guildID: 10, tallyName: "test", originalAuthorID: 50))
    let firstCount = try #require(try firstMatch.countToSave(after: nil))
    #expect(firstCount == TallyCount(total: 1, lastCountedAt: messageTime))

    let tooSoon = match(after: 59.999)
    #expect(try tooSoon.countToSave(after: firstCount) == nil)
    #expect(tooSoon.reaction.reactions == ["🇧", "🇦", "🇩"])
    #expect(try match(after: -5).countToSave(after: firstCount) == nil)

    let atExpiry = match(after: 60)
    #expect(try atExpiry.countToSave(after: firstCount) == TallyCount(
        total: 2, lastCountedAt: messageTime.addingTimeInterval(60)
    ))
    #expect(atExpiry.reaction.reactions == tooSoon.reaction.reactions)
}

@Test("Disabling the cooldown counts messages with the same timestamp")
private func zeroCooldown() throws {
    let update = TallyCountUpdate(
        tally: try countedTally(), guildID: 1, originalAuthorID: 2, messageTimestamp: messageTime
    )
    let previous = TallyCount(total: 4, lastCountedAt: messageTime)
    #expect(try update.countToSave(after: previous) == TallyCount(total: 5, lastCountedAt: messageTime))
}

@Test("A full counter can cool down and reports overflow on its next eligible increment")
private func countOverflow() throws {
    let update = TallyCountUpdate(
        tally: try countedTally(cooldownSeconds: 1), guildID: 1, originalAuthorID: 2, messageTimestamp: messageTime
    )
    #expect(try update.countToSave(after: TallyCount(total: .max, lastCountedAt: messageTime)) == nil)
    let full = TallyCount(total: .max, lastCountedAt: messageTime.addingTimeInterval(-1))
    #expect(throws: TallyCountUpdate.CountError.overflow) { try update.countToSave(after: full) }
}

@Test("Cooldowns and counts are independent for each guild, tally and original author")
private func cooldownScope() throws {
    let first = try countedTally("first", cooldownSeconds: 60)
    let second = try countedTally("second", cooldownSeconds: 60)
    let matches = [
        TallyCountUpdate(tally: first, guildID: 1, originalAuthorID: 3, messageTimestamp: messageTime),
        TallyCountUpdate(tally: first, guildID: 2, originalAuthorID: 3, messageTimestamp: messageTime),
        TallyCountUpdate(tally: second, guildID: 1, originalAuthorID: 3, messageTimestamp: messageTime),
        TallyCountUpdate(tally: first, guildID: 1, originalAuthorID: 4, messageTimestamp: messageTime),
    ]
    var counts: [TallyCount.Key: TallyCount] = [:]
    for match in matches {
        let next = try #require(try match.countToSave(after: counts[match.key]))
        counts[match.key] = next
        #expect(next.total == 1)
    }
    #expect(counts.count == 4)
    for match in matches {
        #expect(try match.countToSave(after: counts[match.key]) == nil)
    }
}

@Test("The top ten use descending count, earlier last count, then lower numeric ID")
private func leaderboardOrder() throws {
    let tally = try countedTally(header: "  **Fans** <:party:12>  ")
    func key(_ userID: UInt64) -> TallyCount.Key {
        TallyCount.Key(guildID: 1, tallyName: tally.name, originalAuthorID: userID)
    }
    var counts: [TallyCount.Key: TallyCount] = [:]
    for userID: UInt64 in 1...13 {
        counts[key(userID)] = TallyCount(total: 1, lastCountedAt: messageTime)
    }
    counts[key(13)] = TallyCount(total: 5, lastCountedAt: messageTime)
    counts[key(12)] = TallyCount(total: 3, lastCountedAt: messageTime.addingTimeInterval(-0.001))
    for userID: UInt64 in [10, 2, .max] {
        counts[key(userID)] = TallyCount(total: 3, lastCountedAt: messageTime)
    }

    let board = TallyLeaderboard(tally: tally, guildID: 1, counts: counts)
    #expect(board.entries.map(\.userID) == [13, 12, 2, 10, .max, 1, 3, 4, 5, 6])
    #expect(board.entries.map(\.count) == [5, 3, 3, 3, 3, 1, 1, 1, 1, 1])
    let lines = board.content.components(separatedBy: "\n")
    try #require(lines.count == 11)
    #expect(lines.first == "**Fans** <:party:12>")
    #expect(lines[1] == "1. <@13> · 5")
    #expect(lines.last == "10. <@6> · 1")
}

@Test("Only positive counts in the requested guild and tally appear under the fallback header")
private func emptyLeaderboard() throws {
    let tally = try countedTally("mine", header: "  ")
    let counts = [
        TallyCount.Key(guildID: 1, tallyName: "mine", originalAuthorID: 2):
            TallyCount(total: 0, lastCountedAt: messageTime),
        TallyCount.Key(guildID: 2, tallyName: "mine", originalAuthorID: 2):
            TallyCount(total: 8, lastCountedAt: messageTime),
        TallyCount.Key(guildID: 1, tallyName: "other", originalAuthorID: 2):
            TallyCount(total: 5, lastCountedAt: messageTime),
    ]
    for snapshot in [[:], counts] {
        let board = TallyLeaderboard(tally: tally, guildID: 1, counts: snapshot)
        #expect(board.entries.isEmpty)
        #expect(board.content == "mine leaderboard\nNobody yet.")
    }
    let literal = try countedTally("__a-b__")
    #expect(TallyLeaderboard(tally: literal, guildID: 1, counts: [:]).header == #"\_\_a\-b\_\_ leaderboard"#)
}
