import Testing

@testable import CIABotCore

private struct KeywordsFixture: Decodable {
    let keyword_redact: [RandomFixture.Row]
    static func rows() throws -> [RandomFixture.Row] {
        let rows = try SharedFixtures.load("topics.json", as: Self.self).keyword_redact
        try #require(rows.count >= 8)
        return rows
    }
}

@Test(arguments: try KeywordsFixture.rows())
private func keywordRedaction(_ row: RandomFixture.Row) throws {
    let chances = try row.chances ?? RandomFixture.load().default_chances
    let trigger = try RedactionFixture.load()
    let candidates = TopicText(row.text).candidates.map(\.key)
    if let ranking = row.ranking {
        #expect(ranking.sorted() == candidates.sorted())
    }
    let requests = TopicRequests(row.ranking == nil ? .unavailable("loading") : .ready)
    let model = TopicScoring(state: { requests.state }, similarities: { text, examples in
        requests.append([text] + examples)
        return examples.map { key in -Double(row.ranking?.firstIndex(of: key) ?? 0) }
    })
    var draws = RedactionDraws(row.draws)
    let result = try Redaction.apply(to: row.text, using: row.matcher(), chances: trigger.defaultChances.settings,
                                     randomChance: chances.random, randomWordChance: chances.random_word,
                                     styles: row.styles ?? trigger.defaultStyles, topicModel: model) { try draws.next($0) }
    #expect(draws.exhausted)
    #expect(result.text.utf8.elementsEqual((row.want ?? row.text).utf8))
    #expect(result.changed == (row.want != nil))
    let shouldRank = row.want != nil && row.ranking?.isEmpty == false
    #expect(requests.requests.count == (shouldRank ? 1 : 0))
    let bounds: [Int]
    switch row.name {
    case "the key word goes, and the others that win their roll", "styles go in message order, not rank order":
        bounds = Array(repeating: 10_000, count: row.ranking?.count ?? 0) + [2, 2]
    case "every place the key word appears, punctuation kept": bounds = [10_000, 2, 2, 2]
    case "not picked": bounds = [10_000]
    case "random chance 0 draws nothing": bounds = []
    case "without candidate words, random words": bounds = [10_000, 10_000, 10_000, 2]
    case "while the model isn't ready, random words": bounds = [10_000, 10_000, 10_000, 10_000, 3, 2]
    case "trigger words come first": bounds = [100]
    default: Issue.record("Missing draw-bound expectations for \(row.name)"); return
    }
    #expect(draws.bounds == bounds)
}
