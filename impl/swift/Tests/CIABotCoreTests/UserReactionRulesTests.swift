import Testing

@testable import CIABotCore

private struct UserReactionFixture: Decodable {
    struct Rule: Decodable, Sendable {
        let user: String
        let reaction: String
        let chance: Int

        func validated() throws -> UserReactionRule {
            let userID = try #require(UInt64(user))
            return try UserReactionRule(userID: userID, reaction: reaction, chance: chance)
        }
    }

    struct Selection: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let rules: [Rule]
        let author: String
        let tallies: [String]?
        let draws: [Int]
        let want: [String]

        var testDescription: String { name }
    }

    struct Invalid: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let rules: [Rule]

        var testDescription: String { name }
    }

    let cases: [Selection]
    let invalid: [Invalid]

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("reactions.json", as: Self.self)
        try #require(!fixture.cases.isEmpty, "reactions.json has no selection cases")
        try #require(!fixture.invalid.isEmpty, "reactions.json has no invalid cases")
        return fixture
    }
}

@Test("Shared user reaction selection", arguments: try UserReactionFixture.load().cases)
private func sharedUserReactionSelection(_ fixture: UserReactionFixture.Selection) throws {
    let rules = try UserReactionRules(fixture.rules.map { try $0.validated() })
    let authorID = try #require(UInt64(fixture.author))
    var draws = fixture.draws.makeIterator()
    let tallies = try (fixture.tallies ?? []).map(ReactionValue.init)
    let selected = try rules.selected(for: authorID, tallies: tallies) { upperBound in
        try #require(upperBound == 100)
        let next = draws.next()
        let roll = try #require(next, "Scripted percent draws exhausted")
        try #require((0 ..< upperBound).contains(roll))
        return roll
    }
    #expect(draws.next() == nil, "Unused scripted percent draws")
    #expect(selected.map { Array($0.stored.utf8) } == fixture.want.map { Array($0.utf8) })
}

@Test("Shared invalid user reaction rules", arguments: try UserReactionFixture.load().invalid)
private func sharedInvalidUserReactionRules(_ fixture: UserReactionFixture.Invalid) {
    #expect(throws: (any Error).self) {
        try UserReactionRules(fixture.rules.map { try $0.validated() })
    }
}

@Test("User reaction rules default to empty and allow up to 25 entries")
private func userReactionLimits() throws {
    #expect(UserReactionRules.defaults.all.isEmpty)
    let rules = try (1 ... 25).map { try UserReactionRule(userID: UInt64($0), reaction: "🐍", chance: 1) }
    let full = try UserReactionRules(rules)
    #expect(full.all.map(\.userID) == rules.map(\.userID))
    let extra = try UserReactionRule(userID: .max, reaction: "🐍", chance: 100)
    #expect(throws: UserReactionRules.ValidationError.tooManyRules) {
        try UserReactionRules(rules + [extra])
    }
}

@Test("Duplicate reactions compare each user's exact trimmed spelling")
private func userReactionDuplicates() throws {
    let first = try UserReactionRule(userID: 1, reaction: "\u{2003}Å", chance: 1)
    let equivalent = try UserReactionRule(userID: 1, reaction: "Å", chance: 100)
    let otherUser = try UserReactionRule(userID: 2, reaction: "Å", chance: 100)
    let distinct = [first, equivalent, otherUser]
    let rules = try UserReactionRules(distinct)
    let selected = rules.selected(for: 1) { _ in 0 }
    #expect(selected.map { Array($0.stored.utf8) } == ["Å", "Å"].map { Array($0.utf8) })

    let duplicate = try UserReactionRule(userID: 1, reaction: "Å\n", chance: 100)
    #expect(throws: UserReactionRules.ValidationError.duplicateReaction(userID: 1, reaction: "Å")) {
        try UserReactionRules(distinct + [duplicate])
    }
}

@Test("Selection keeps each spelled word's letters grouped for ordered delivery")
private func userReactionGroups() throws {
    let rules = try UserReactionRules([
        UserReactionRule(userID: .max, reaction: "🇱🇮🇧", chance: 100),
        UserReactionRule(userID: .max, reaction: "👀", chance: 100),
    ])
    #expect(rules.selected(for: .max).map(\.reactions) == [["🇱", "🇮", "🇧"], ["👀"]])
}

@Test("A single regional indicator reserves the spelling even when it comes from a tally")
private func spelledReactionSingleIndicator() throws {
    let rules = try UserReactionRules([
        UserReactionRule(userID: 1, reaction: "🇬", chance: 50),
        UserReactionRule(userID: 1, reaction: "🇺🇵", chance: 100),
        UserReactionRule(userID: 1, reaction: "👍", chance: 100),
    ])
    #expect(rules.selected(for: 1) { _ in 0 }.map(\.stored) == ["🇬", "👍"])
    #expect(rules.selected(for: 1) { _ in 50 }.map(\.stored) == ["🇺🇵", "👍"])
    let tally = try ReactionValue("🇦")
    #expect(rules.selected(for: 1, tallies: [tally]) { _ in 0 }.map(\.stored) == ["👍"])
}
