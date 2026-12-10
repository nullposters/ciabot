import Testing

@testable import CIABotCore

private struct MatchCase: Decodable, Sendable, CustomTestStringConvertible {
    struct Term: Decodable, Sendable {
        let text: String
        let mode: String?
    }

    let name: String
    let terms: [Term]
    let text: String
    let want: [String]

    var testDescription: String { name }
}

@Test("Shared match fixture", arguments: try SharedFixtures.cases("match.json", as: MatchCase.self))
private func sharedMatchCase(_ fixture: MatchCase) throws {
    let terms = try fixture.terms.map { MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode)) }
    let matches = Matcher(terms: terms).matches(in: fixture.text)
    let expected = fixture.want.map { Array($0.unicodeScalars) }
    #expect(matches.map { Array(fixture.text.unicodeScalars[$0.span]) } == expected)
}

@Test("The longest occurrence wins and identical spans keep the first eligible term")
private func winningTermOrder() {
    let matcher = Matcher(terms: [
        MatchTerm(text: ""),
        MatchTerm(text: "bOmB"),
        MatchTerm(text: "bomb", mode: .substring),
        MatchTerm(text: "bomb panic"),
    ])
    let text = "BOMB \n\tpanic, bomb, megabomb"
    let matches = matcher.matches(in: text)
    #expect(matches.map(\.termIndex) == [3, 1, 2])
    #expect(matches.map { String(text.unicodeScalars[$0.span]) } == ["BOMB \n\tpanic", "bomb", "bomb"])
}

@Test("Matching compares lowercase scalars and preserves boundaries inside a grapheme")
private func scalarMatching() {
    let matcher = Matcher(terms: [
        MatchTerm(text: "strasse"),
        MatchTerm(text: "É"),
        MatchTerm(text: "e\u{301}"),
        MatchTerm(text: "i"),
        MatchTerm(text: "b", mode: .substring),
        MatchTerm(text: "ος"),
        MatchTerm(text: "οσ"),
    ])
    let text = "Straße E\u{301} İ B\u{301} ΟΣ"
    let matches = matcher.matches(in: text)
    let expected = ["E\u{301}", "İ", "B", "ΟΣ"]
    #expect(matches.map(\.termIndex) == [2, 3, 4, 6])
    #expect(matches.map { Array(text.unicodeScalars[$0.span]) } == expected.map { Array($0.unicodeScalars) })
}

@Test("A term containing masked syntax stays ineligible when its message slice is unmasked")
private func maskedTerms() {
    let matcher = Matcher(terms: [
        MatchTerm(text: "http://x", mode: .substring),
        MatchTerm(text: "@here", mode: .substring),
        MatchTerm(text: "x", mode: .substring),
    ])
    let text = "ahttp://x @hereX"
    let matches = matcher.matches(in: text)
    #expect(matches.map(\.termIndex) == [2, 2])
    #expect(matches.map { String(text.unicodeScalars[$0.span]) } == ["x", "X"])
}
