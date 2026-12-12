import Testing

@testable import CIABotCore

private struct DossierFixture: Decodable {
    struct Interest: Decodable {
        let interest: String
        let examples: [String]
    }
    struct List: Decodable, CustomTestStringConvertible {
        let name: String
        let interests: [String]
        var testDescription: String { name }
    }
    struct Closest: Decodable, CustomTestStringConvertible {
        let name: String
        let interests: [String]
        let scores: [Double]
        let want: String?
        var testDescription: String { name }
    }
    struct File: Decodable, CustomTestStringConvertible {
        struct Totals: Decodable {
            let messages, scored, redactions: Int?
            let interests, channels, replies, hours: [String:Int]?
            var aggregate: DossierTotals {
                .init(messages: messages ?? 0, scored: scored ?? 0, redactions: redactions ?? 0,
                      hours: (0..<24).map { hours?[String($0)] ?? 0 }, interests: interests ?? [:],
                      channels: channels ?? [:], replies: replies ?? [:])
            }
        }
        struct TopTally: Decodable {
            let name: String
            let count: UInt64
            init(from decoder: any Decoder) throws {
                var pair = try decoder.unkeyedContainer()
                name = try pair.decode(String.self)
                count = try pair.decode(UInt64.self)
            }
        }
        let name, agent, display_name, want: String
        let days_enlisted: Int
        let totals: Totals
        let top_tally: TopTally?
        let topic_model: String?
        let interests: [String]?
        var testDescription: String { name }
    }

    let invalid_interests, valid_interests: [List]
    let built_in_interests: [Interest]
    let closest: [Closest]
    let files: [File]
    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("dossiers.json", as: Self.self)
        try #require(fixture.invalid_interests.count >= 6 && fixture.valid_interests.count >= 3)
        try #require(fixture.built_in_interests.count == 31 && fixture.closest.count >= 5 && fixture.files.count >= 25)
        return fixture
    }
}

@Suite private struct DossierFixtures {
    @Test func builtIn() throws {
        let fixture = try DossierFixture.load()
        #expect(DossierInterests.builtIn == fixture.built_in_interests.map { ScoringTopic(name: $0.interest, examples: $0.examples) })
        #expect(DossierInterests.all(["camping"]).last == ScoringTopic(name: "camping", examples: ["camping"]))
    }

    @Test(arguments: try DossierFixture.load().invalid_interests)
    func invalid(_ row: DossierFixture.List) { #expect(!DossierInterests.isValid(row.interests)) }

    @Test(arguments: try DossierFixture.load().valid_interests)
    func valid(_ row: DossierFixture.List) { #expect(DossierInterests.isValid(row.interests)) }

    @Test(arguments: try DossierFixture.load().closest)
    func closest(_ row: DossierFixture.Closest) {
        #expect(row.interests.count == row.scores.count)
        #expect(DossierInterests.closest(row.interests, scores: Dictionary(uniqueKeysWithValues: zip(row.interests, row.scores))) == row.want)
    }

    @Test(arguments: try DossierFixture.load().files)
    func files(_ row: DossierFixture.File) throws {
        let userID = try #require(UInt64(row.agent))
        let result = DossierRenderer.render(userID: userID, displayName: row.display_name, daysEnlisted: row.days_enlisted,
                                           totals: row.totals.aggregate, interests: row.interests ?? [],
                                           state: row.topic_model.map(TopicScoring.State.unavailable) ?? .ready,
                                           topTally: row.top_tally.map { ($0.name, $0.count) })
        #expect(result.utf8.elementsEqual(row.want.utf8), "Rendered \(result)")
    }

    @Test func wideTotalsAndEscapedDisplayName() {
        let day = DossierTotals(messages: Int.max, redactions: Int.max, channels: ["7": Int.max])
        let result = DossierRenderer.render(userID: 42, displayName: "**_a|b_**", daysEnlisted: 3,
                                           days: [day, day], interests: [], state: .ready)
        #expect(result.hasPrefix("**FILE #0042 — \\*\\*\\_A\\|B\\_\\*\\***"))
        #expect(result.contains("18,446,744,073,709,551,614 messages"))
        #expect(result.contains("<#7> 100%"))
        #expect(result.hasSuffix("**RED**"))
    }

    @Test func interestScoringStates() {
        let recorder = TopicRequests(.unavailable("loading"))
        let model = TopicScoring(state: { recorder.state }, similarities: { text, examples in
            recorder.append([text] + examples)
            return examples.map { text == "tent poles" && $0 == "camping" ? 0.75 : -0.6 }
        })
        #expect(!DossierInterests.classify(TopicText("tent poles"), custom: ["camping"], model: model).scored)
        recorder.set(.ready)
        #expect(!DossierInterests.classify(TopicText("tent"), custom: ["camping"], model: model).scored)
        #expect(recorder.requests.isEmpty)
        let winner = DossierInterests.classify(TopicText("tent poles"), custom: ["camping"], model: model)
        #expect(winner.scored && winner.interest == "camping")
        let noMatch = DossierInterests.classify(TopicText("other example"), custom: [], model: model)
        #expect(noMatch.scored && noMatch.interest == nil)
        #expect(recorder.requests.count == 2)
    }
}
