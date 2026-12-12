import Testing

@testable import CIABotCore

struct RandomFixture: Decodable {
    struct Chances: Decodable, Sendable {
        let random: Int
        let random_word: Int
    }

    struct Row: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let text: String
        let triggers: [RedactionFixture.MessageCase.Trigger]?
        let styles: [String]?
        let chances: Chances?
        let draws: [Int]
        let want: String?
        let ranking: [String]?

        var testDescription: String { name }

        func matcher() throws -> Matcher {
            Matcher(terms: try (triggers ?? []).map { MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode)) })
        }
    }

    let default_chances: Chances
    let cases: [Row]

    static func load() throws -> Self {
        let file = try SharedFixtures.load("random_redact.json", as: Self.self)
        try #require(file.cases.count >= 12)
        return file
    }
}

struct RedactionDraws {
    private var values: ArraySlice<Int>
    private(set) var bounds: [Int] = []
    init(_ values: [Int]) { self.values = values[...] }
    var exhausted: Bool { values.isEmpty }

    mutating func next(_ upperBound: Int) throws -> Int {
        let next = values.popFirst()
        let value = try #require(next, "Missing draw for IntN(\(upperBound))")
        try #require((0..<upperBound).contains(value), "Draw \(value) outside IntN(\(upperBound))")
        bounds.append(upperBound)
        return value
    }
}

@Test(arguments: try RandomFixture.load().cases)
private func randomRedactionCases(_ row: RandomFixture.Row) throws {
    let chances = try row.chances ?? RandomFixture.load().default_chances
    let trigger = try RedactionFixture.load()
    var draws = RedactionDraws(row.draws)
    let result = try Redaction.apply(to: row.text, using: row.matcher(), chances: trigger.defaultChances.settings,
                                     randomChance: chances.random, randomWordChance: chances.random_word,
                                     styles: row.styles ?? trigger.defaultStyles) { try draws.next($0) }
    #expect(draws.exhausted)
    #expect(result.changed == (row.want != nil))
    #expect(result.text.utf8.elementsEqual((row.want ?? row.text).utf8))
}
