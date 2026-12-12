import Foundation
import Testing

@testable import CIABotCore

private struct TopicTallyFixture: Decodable {
    struct Row: Decodable, CustomTestStringConvertible {
        struct Tally: Decodable {
            let name: String
            let topic: [String]?
            let threshold: Int?
            let words: [RedactionFixture.MessageCase.Trigger]?
            let skip_urls: Bool?
        }
        let name, text: String
        let scores: [String: Double]?
        let want: [String]
        let tallies: [Tally]
        var testDescription: String { name }
    }
    let counting: [Row]

    static func rows() throws -> [Row] {
        let rows = try SharedFixtures.load("topics.json", as: Self.self).counting
        try #require(rows.count >= 8)
        return rows
    }
}

@Test(arguments: try TopicTallyFixture.rows())
private func topicTallyCounting(_ row: TopicTallyFixture.Row) throws {
    let tallies = try TallyDefinitions(row.tallies.map { tally in
        let words = try (tally.words ?? []).map { MatchTerm(text: $0.text, mode: try MatchMode.parse($0.mode)) }
        return try TallyDefinition(name: tally.name, words: words, reaction: "👍", skipURLs: tally.skip_urls ?? false,
                                   topic: tally.topic ?? [], topicThreshold: tally.threshold ?? 35)
    })
    let requests = TopicRequests(row.scores == nil ? .unavailable("off") : .ready)
    let expected = row.tallies.filter { row.scores?[$0.name] != nil }
    let model = TopicScoring(state: { requests.state }, similarities: { text, examples in
        requests.append([text] + examples)
        return expected.flatMap { tally in Array(repeating: row.scores?[tally.name] ?? 0, count: tally.topic?.count ?? 0) }
    })
    let matches = tallies.matching(in: row.text, topicModel: model)
    #expect(matches.map(\.name) == row.want)
    let expectedBatches = expected.isEmpty || TopicText(row.text).wordCount < 2 ? [] :
        [[TopicText(row.text).plainText] + expected.flatMap { $0.topic ?? [] }]
    #expect(requests.requests == expectedBatches)
    for match in matches {
        let update = TallyCountUpdate(tally: match, guildID: 3, originalAuthorID: 4, messageTimestamp: .distantPast)
        #expect(update.key.originalAuthorID == 4)
        #expect(update.key.tallyName == match.name)
        #expect(try update.countToSave(after: nil)?.total == 1)
        #expect(update.reaction.reactions == ["👍"])
    }
}
