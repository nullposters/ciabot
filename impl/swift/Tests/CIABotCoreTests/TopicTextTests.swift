import Testing

@testable import CIABotCore

private struct TopicTextFixture: Decodable {
    struct Plain: Decodable, CustomTestStringConvertible {
        let name, text, want: String
        let scored: Bool
        var testDescription: String { name }
    }

    struct Candidates: Decodable, CustomTestStringConvertible {
        struct Word: Decodable {
            let key: String
            let spans: [String]
        }
        let name, text: String
        let want: [Word]
        var testDescription: String { name }
    }
    let stopwords: [String]
    let plain_text: [Plain]
    let candidates: [Candidates]

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("topics.json", as: Self.self)
        try #require(fixture.stopwords.count == 288 && fixture.plain_text.count >= 6 && fixture.candidates.count >= 8)
        return fixture
    }
}

@Suite private struct topicText {
    @Test func stopwords() throws {
        #expect(TopicText.stopwords == Set(try TopicTextFixture.load().stopwords))
    }

    @Test(arguments: try TopicTextFixture.load().plain_text)
    func plain(_ row: TopicTextFixture.Plain) {
        let result = TopicText(row.text)
        #expect(result.plainText == row.want)
        #expect((result.wordCount >= 2) == row.scored)
    }

    @Test(arguments: try TopicTextFixture.load().candidates)
    func candidates(_ row: TopicTextFixture.Candidates) {
        let result = TopicText(row.text).candidates
        #expect(result.map(\.key) == row.want.map(\.key))
        #expect(result.map { candidate in candidate.spans.map { String(row.text.unicodeScalars[$0]) } } == row.want.map(\.spans))
    }
}
