import Testing

@testable import CIABotCore

private struct TallyFixture: Decodable {
    struct Word: Decodable, Sendable {
        let text: String
        let mode: String?
    }

    struct DefaultTally: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let words: [Word]
        let reaction: String
        let header: String
        let cooldownSeconds: Int
        let skipURLs: Bool

        enum CodingKeys: String, CodingKey {
            case name, words, reaction, header
            case cooldownSeconds = "cooldown_s"
            case skipURLs = "skip_urls"
        }

        var testDescription: String { name }
    }

    struct CountCase: Decodable, Sendable, CustomTestStringConvertible {
        struct Tally: Decodable, Sendable {
            let name: String
            let words: [Word]
            let skipURLs: Bool?

            enum CodingKeys: String, CodingKey {
                case name, words
                case skipURLs = "skip_urls"
            }
        }

        let name: String
        let tallies: [Tally]
        let text: String
        let want: [String]

        var testDescription: String { name }
    }

    struct ReactionCase: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let reaction: String
        let want: [String]?
        let invalid: Bool?

        var testDescription: String { name }
    }

    let defaultTallies: [DefaultTally]
    let counting: [CountCase]
    let reactions: [ReactionCase]

    enum CodingKeys: String, CodingKey {
        case defaultTallies = "default_tallies"
        case counting, reactions
    }

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("tally.json", as: Self.self)
        try #require(!fixture.defaultTallies.isEmpty, "tally.json has no default tallies")
        try #require(!fixture.counting.isEmpty, "tally.json has no counting cases")
        try #require(!fixture.reactions.isEmpty, "tally.json has no reaction cases")
        return fixture
    }
}

@Test("Shared tally defaults", arguments: try TallyFixture.load().defaultTallies)
private func sharedTallyDefaults(_ fixture: TallyFixture.DefaultTally) throws {
    let defaults = TallyDefinitions.defaults.all
    let expectedNames = try TallyFixture.load().defaultTallies.map(\.name)
    #expect(defaults.map(\.name) == expectedNames)
    let actual = try #require(defaults.first { $0.name == fixture.name })
    #expect(actual.words.map(\.text) == fixture.words.map(\.text))
    #expect(actual.words.map(\.mode.rawValue) == fixture.words.map { $0.mode ?? "word" })
    #expect(actual.reaction.stored == fixture.reaction)
    #expect(actual.header == fixture.header)
    #expect(actual.cooldownSeconds == fixture.cooldownSeconds)
    #expect(actual.skipURLs == fixture.skipURLs)
}

@Test("Shared tally counting", arguments: try TallyFixture.load().counting)
private func sharedTallyCounting(_ fixture: TallyFixture.CountCase) throws {
    let tallies = try TallyDefinitions(fixture.tallies.map { tally in
        let words = try tally.words.map { MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode)) }
        return try TallyDefinition(name: tally.name, words: words, reaction: "😀", skipURLs: tally.skipURLs ?? false)
    })
    #expect(tallies.matching(in: fixture.text).map(\.name) == fixture.want)
}

@Test("Shared tally reactions", arguments: try TallyFixture.load().reactions)
private func sharedTallyReactions(_ fixture: TallyFixture.ReactionCase) throws {
    if fixture.invalid == true {
        try #require(fixture.want == nil)
        #expect(throws: ReactionValue.ValidationError.self) { try ReactionValue(fixture.reaction) }
    } else {
        let expected = try #require(fixture.want)
        let value = try ReactionValue(fixture.reaction)
        #expect(value.reactions == expected)
        #expect(value.stored == expected.joined())
    }
}

private func tally(
    name: String = "test", words: [MatchTerm] = [MatchTerm(text: "hello")],
    header: String = "", cooldownSeconds: Int = 0
) throws -> TallyDefinition {
    try TallyDefinition(name: name, words: words, reaction: "😀", header: header, cooldownSeconds: cooldownSeconds)
}

@Test("Tally names use only the lowercase ASCII alphabet, digits, hyphens and underscores")
private func tallyNameLimits() throws {
    for name in ["a", "0-_", String(repeating: "z", count: 32)] {
        #expect(try tally(name: name).name == name)
    }
    for invalid in ["", "JS", "name ", ".net", "é", "１", String(repeating: "z", count: 33)] {
        #expect(throws: TallyDefinition.ValidationError.invalidName) { try tally(name: invalid) }
    }
}

@Test("Tallies validate word counts, scalar lengths, whitespace and case-insensitive duplicates")
private func tallyWordLimits() throws {
    let words = (1 ... 50).map { MatchTerm(text: "word\($0)") }
    #expect(try tally(words: words).words.count == 50)
    for invalid in [[], words + [MatchTerm(text: "extra")]] {
        #expect(throws: TallyDefinition.ValidationError.invalidWordCount) { try tally(words: invalid) }
    }

    let atLimit = String(repeating: "e\u{301}", count: 50)
    #expect(try tally(words: [MatchTerm(text: atLimit)]).words.first?.text == atLimit)
    for invalid in ["", atLimit + "x"] {
        #expect(throws: TallyDefinition.ValidationError.invalidWordLength) {
            try tally(words: [MatchTerm(text: invalid)])
        }
    }
    for invalid in ["\u{85}", "  ", "\u{2003}word", "word\t"] {
        #expect(throws: TallyDefinition.ValidationError.untrimmedWord) {
            try tally(words: [MatchTerm(text: invalid)])
        }
    }
    #expect(throws: TallyDefinition.ValidationError.duplicateWord("i")) {
        try tally(words: [MatchTerm(text: "İ"), MatchTerm(text: "i", mode: .substring)])
    }
    let distinctWords = ["É", "E\u{301}", "ß", "ss"].map { MatchTerm(text: $0) }
    #expect(try tally(words: distinctWords).words.count == 4)
}

@Test("Headers retain internal whitespace and markup and cooldowns use whole seconds up to seven days")
private func tallyHeaderAndCooldown() throws {
    let header = String(repeating: "e\u{301}", count: 100)
    let definition = try tally(header: "\u{A0}" + header + "\n", cooldownSeconds: 604_800)
    #expect(definition.header.utf8.elementsEqual(header.utf8))
    #expect(definition.cooldownSeconds == 604_800)
    #expect(try tally(header: "\u{2003}\n").header.isEmpty)
    #expect(try tally(header: " **top**\n  <:aa:1> ").header == "**top**\n  <:aa:1>")
    #expect(throws: TallyDefinition.ValidationError.headerTooLong) { try tally(header: header + "x") }
    for invalid in [-1, 604_801] {
        #expect(throws: TallyDefinition.ValidationError.invalidCooldown) { try tally(cooldownSeconds: invalid) }
    }
    let ordinary = try tally()
    #expect(ordinary.header.isEmpty)
    #expect(ordinary.cooldownSeconds == 0)
    #expect(!ordinary.skipURLs)
}

@Test("Each server can have from zero to 25 uniquely named tallies")
private func tallyCollectionLimits() throws {
    let empty = try TallyDefinitions([])
    #expect(empty.matching(in: "hello").isEmpty)
    let all = try (1 ... 25).map { try tally(name: "t\($0)") }
    #expect(try TallyDefinitions(all).all.map(\.name) == all.map(\.name))
    #expect(throws: TallyDefinitions.ValidationError.tooManyTallies) {
        try TallyDefinitions(all + [tally(name: "another")])
    }
    #expect(throws: TallyDefinitions.ValidationError.duplicateName("t1")) {
        try TallyDefinitions([all[0], all[0]])
    }
}

@Test("Reaction length counts trimmed scalars and custom emoji use ASCII names and IDs")
private func tallyReactionLimits() throws {
    let atLimit = String(repeating: "☹\u{FE0F}", count: 50)
    let trimmed = try ReactionValue("\u{85}" + atLimit + "\u{A0}")
    #expect(trimmed.stored.utf8.elementsEqual(atLimit.utf8))
    #expect(throws: ReactionValue.ValidationError.self) { try ReactionValue(atLimit + "é") }

    let longName = String(repeating: "A", count: 32)
    let longID = String(repeating: "9", count: 20)
    for value in ["<:a_:0>", "<a:\(longName):\(longID)>", "#️⃣", "*️⃣", "👩🏽‍💻", "é"] {
        #expect(try ReactionValue(value).reactions == [value])
    }
    for raw in ["<:a:0>", "<:aa:>", "<:aa:１２>", "<:aa-b:1>", "<:Äa:1>",
                "<:\(longName)A:1>", "<:ok:\(longID)1>", "x😀", "😀+", "😀\u{A0}😀", "1#*"] {
        #expect(throws: ReactionValue.ValidationError.self) { try ReactionValue(raw) }
    }

    #expect(throws: ReactionValue.ValidationError.self) {
        try TallyDefinition(name: "x", words: [MatchTerm(text: "hello")], reaction: ":smile:")
    }
}

private struct TopicTalliesFixture: Decodable {
    struct Row: Decodable, Sendable, CustomTestStringConvertible {
        struct Inputs: Decodable, Sendable {
            let name: String
            let words: [TallyFixture.Word]?
            let topic: [String]?
            let threshold: Int?
        }
        let name: String
        let tally: Inputs
        var testDescription: String { name }

        func definition() throws -> TallyDefinition {
            try TallyDefinition(name: tally.name, words: (tally.words ?? []).map {
                MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode))
            }, reaction: "🐈", topic: tally.topic ?? [], topicThreshold: tally.threshold ?? TallyDefinition.defaultTopicThreshold)
        }
    }
    let default_threshold: Int
    let valid_tallies: [Row]
    let invalid_tallies: [Row]

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("topics.json", as: Self.self)
        try #require(!fixture.valid_tallies.isEmpty && !fixture.invalid_tallies.isEmpty)
        return fixture
    }
}

@Test("Shared topic tally definitions", arguments: try TopicTalliesFixture.load().valid_tallies)
private func validTopicTallyDefinition(_ row: TopicTalliesFixture.Row) throws {
    let definition = try row.definition()
    let defaultThreshold = try TopicTalliesFixture.load().default_threshold
    #expect(TallyDefinition.defaultTopicThreshold == defaultThreshold)
    #expect(definition.topicThreshold == row.tally.threshold ?? defaultThreshold)
    #expect(definition.topic == row.tally.topic ?? [])
}

@Test("Shared invalid topic tally definitions", arguments: try TopicTalliesFixture.load().invalid_tallies)
private func invalidTopicTallyDefinition(_ row: TopicTalliesFixture.Row) throws {
    #expect(throws: TallyDefinition.ValidationError.self) { try row.definition() }
}
