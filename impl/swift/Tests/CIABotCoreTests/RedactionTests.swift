import Testing

@testable import CIABotCore

struct RedactionFixture: Decodable {
    struct Chances: Decodable, Sendable {
        let base: Int
        let escalation: Int
        let max: Int

        var settings: Redaction.Chances {
            Redaction.Chances(base: base, escalation: escalation, max: max)
        }
    }

    struct ChanceCase: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let n: Int
        let chances: Chances?
        let want: Int

        var testDescription: String { name }
    }

    struct MessageCase: Decodable, Sendable, CustomTestStringConvertible {
        struct Trigger: Decodable, Sendable {
            let text: String
            let mode: String?
        }

        struct Expected: Decodable, Sendable {
            let text: String
            let changed: Bool
            let found: Int
            let redacted: Int
        }

        let name: String
        let triggers: [Trigger]
        let chances: Chances?
        let styles: [String]?
        let text: String
        let draws: [Int]
        let want: Expected

        var testDescription: String { name }
    }

    let defaultChances: Chances
    let defaultStyles: [String]
    let chances: [ChanceCase]
    let cases: [MessageCase]

    enum CodingKeys: String, CodingKey {
        case defaultChances = "default_chances"
        case defaultStyles = "default_styles"
        case chances, cases
    }

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("redact.json", as: Self.self)
        try #require(!fixture.chances.isEmpty, "redact.json has no chance cases")
        try #require(!fixture.cases.isEmpty, "redact.json has no message cases")
        return fixture
    }
}

@Test("Shared redaction defaults")
private func sharedRedactionDefaults() throws {
    let fixture = try RedactionFixture.load()
    let chances = Redaction.Chances()
    #expect(chances.base == fixture.defaultChances.base)
    #expect(chances.escalation == fixture.defaultChances.escalation)
    #expect(chances.max == fixture.defaultChances.max)
    #expect(Redaction.defaultStyles == fixture.defaultStyles)
}

@Test("Shared redaction chance", arguments: try RedactionFixture.load().chances)
private func sharedRedactionChance(_ fixture: RedactionFixture.ChanceCase) {
    let chances = fixture.chances?.settings ?? Redaction.Chances()
    #expect(chances.percent(at: fixture.n) == fixture.want)
}

@Test("Shared redaction message", arguments: try RedactionFixture.load().cases)
private func sharedRedactionMessage(_ fixture: RedactionFixture.MessageCase) throws {
    let matcher = Matcher(terms: try fixture.triggers.map {
        MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode))
    })
    var draws = fixture.draws.makeIterator()
    let result = try Redaction.apply(
        to: fixture.text,
        using: matcher,
        chances: fixture.chances?.settings ?? Redaction.Chances(),
        randomChance: 0,
        styles: fixture.styles ?? []
    ) { upperBound in
        let next = draws.next()
        let value = try #require(next, "Script exhausted at upper bound \(upperBound)")
        try #require(upperBound > 0)
        try #require((0 ..< upperBound).contains(value), "Draw \(value) is out of range")
        return value
    }

    #expect(draws.next() == nil, "Unused scripted draws")
    #expect(result.text.utf8.elementsEqual(fixture.want.text.utf8))
    #expect(result.changed == fixture.want.changed)
    #expect(result.found == fixture.want.found)
    #expect(result.redacted == fixture.want.redacted)
}

@Test("Redaction asks for a bounded style draw immediately after each hit")
private func redactionDrawBounds() throws {
    let matcher = Matcher(terms: [MatchTerm(text: "js", mode: .substring)])
    var scripted = [19, 1, 35, 49, 0].makeIterator()
    var bounds: [Int] = []
    let result = try Redaction.apply(to: "js js js", using: matcher, styles: ["[A]", "[B]"]) { bound in
        bounds.append(bound)
        let next = scripted.next()
        return try #require(next)
    }

    #expect(bounds == [100, 2, 100, 100, 2])
    #expect(scripted.next() == nil)
    #expect(result.text == "`[B]` js `[A]`")
}

@Test("Redaction preserves surrounding bytes when matches and backticks split grapheme clusters")
private func redactionPreservesScalarSlices() {
    let matcher = Matcher(terms: [MatchTerm(text: "b", mode: .substring)])
    let text = "e\u{301} \u{600}`b\u{301}"
    let result = Redaction.apply(to: text, using: matcher, styles: ["` \u{2003}A\u{301}`\u{2003}"]) { _ in 0 }
    let expected = "e\u{301} \u{600}`\u{200B}`A\u{301}`\u{301}"
    #expect(result.text.utf8.elementsEqual(expected.utf8))
}

@Test("Chance clamps the full result even when an intermediate would overflow")
private func redactionChanceOverflow() {
    let increasing = Redaction.Chances(base: Int.min + 1, escalation: Int.max / 2 + 1)
    let decreasing = Redaction.Chances(base: Int.max, escalation: Int.min)
    #expect(increasing.percent(at: 2) == 1)
    #expect(increasing.percent(at: Int.max) == 90)
    #expect(decreasing.percent(at: Int.max) == 0)
}

@Test("Redaction can apply styles using the production draw source")
private func productionRedactionDraw() {
    let matcher = Matcher(terms: [MatchTerm(text: "js")])
    let result = Redaction.apply(to: "js", using: matcher, chances: .init(base: 100, max: 100), styles: ["[A]"])
    #expect(result.text == "`[A]`")
    #expect(result.changed)
}
