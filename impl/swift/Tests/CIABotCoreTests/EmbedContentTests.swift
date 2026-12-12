import Testing

@testable import CIABotCore

private struct EmbedContentCase<Expected: Decodable & Sendable>: Decodable, Sendable, CustomTestStringConvertible {
    let name: String
    let text: String
    let rules: [EmbedFixtureRule]?
    let want: Expected
    let hidePreviews: Bool?
    let upload: [String]?

    enum CodingKeys: String, CodingKey {
        case name, text, rules, want, upload
        case hidePreviews = "hide_previews"
    }

    var testDescription: String { name }

    // The cross-language fixtures describe the original whole-query behavior.
    func content(mode: TrackingMode = .fake) throws -> EmbedContent {
        let list = try rules?.map { try $0.validated() } ?? EmbedRules.defaults.all
        return try EmbedContent(text, rules: EmbedRules(list, trackingMode: mode))
    }
}

private struct TrackingFixture: Decodable {
    let tracking: [EmbedContentCase<Bool>]

    static func cases() throws -> [EmbedContentCase<Bool>] {
        let fixture = try SharedFixtures.load("embed_replace.json", as: Self.self)
        try #require(!fixture.tracking.isEmpty, "embed_replace.json has no tracking cases")
        return fixture.tracking
    }
}

@Test("Shared embed reply", arguments: try SharedFixtures.cases("embed.json", as: EmbedContentCase<[String]>.self),
      [TrackingMode.fake, .clean])
private func sharedEmbedReply(_ fixture: EmbedContentCase<[String]>, mode: TrackingMode) throws {
    let message = try fixture.content(mode: mode).reply { _ in "" }
    let expected = fixture.want.isEmpty ? nil : fixture.want.joined(separator: "\n")
    #expect(message?.text == expected)
    if let upload = fixture.upload {
        #expect((message?.candidates.compactMap(\.fetchURL) ?? []) == upload)
    }
    let hidePreviews = try #require(fixture.hidePreviews as Bool?)
    #expect((message?.suppressPreviews ?? false) == hidePreviews)
}

@Test("Shared embed replacement", arguments: try SharedFixtures.cases("embed_replace.json", as: EmbedContentCase<String?>.self))
private func sharedEmbedReplacement(_ fixture: EmbedContentCase<String?>) throws {
    let message = try fixture.content().replacement { _ in "" }
    #expect(message?.text == fixture.want)
    #expect(message?.suppressPreviews != true)
}

@Test("Shared embed tracking", arguments: try TrackingFixture.cases())
private func sharedEmbedTracking(_ fixture: EmbedContentCase<Bool>) throws {
    let content = try fixture.content()
    #expect((content.reply { _ in "" }?.hasTrackingJunk ?? false) == fixture.want)
    #expect((content.replacement { _ in "" }?.hasTrackingJunk ?? false) == fixture.want)
}

@Test("Replies deduplicate exact URL bytes, keep the first five and fake only the selected queries")
private func deduplicatingReply() throws {
    let original = [
        "https://x.com/é?q=8", "https://x.com/e\u{301}?q=7", "https://twitter.com/é?q=6",
        "https://x.com/c?q=5", "https://x.com/d?q=4", "https://x.com/e?q=3", "https://x.com/f?q=2",
    ]
    var queries: [String] = []
    let message = try #require(EmbedContent(original.joined(separator: " "), rules: .previousDefaults).reply { query in
        queries.append(query)
        return FakeQuery.apply(to: query) { _ in queries.count }
    })
    #expect(queries == ["?q=8", "?q=7", "?q=5", "?q=4", "?q=3"])
    let expected = ["é?q=1", "e\u{301}?q=2", "c?q=3", "d?q=4", "e?q=5"]
        .map { "https://fxtwitter.com/" + $0 }.joined(separator: "\n")
    #expect(message.text.utf8.elementsEqual(expected.utf8))
    #expect(!message.suppressPreviews)
    #expect(message.hasTrackingJunk)
}

@Test("Tracking is reported even when only a duplicate or a sixth link has a query", arguments: ["1", "6"])
private func trackingAfterLimit(_ lastPath: String) throws {
    let firstFive = (1...5).map { "https://x.com/\($0)" }
    let links = firstFive + ["https://x.com/\(lastPath)?tracking=1"]
    let content = EmbedContent(links.joined(separator: " "), rules: .previousDefaults)
    let reply = try #require(content.reply { query in
        Issue.record("No selected reply URL has a query to fake: \(query)")
        return ""
    })
    #expect(reply.hasTrackingJunk)
    #expect(reply.suppressPreviews == (lastPath == "1"))
    let replacement = try #require(content.replacement { _ in "?tracking=5" })
    #expect(replacement.hasTrackingJunk)
    #expect(replacement.text.hasSuffix("https://fxtwitter.com/\(lastPath)?tracking=5"))
}

@Test("Replacements fake every tracked occurrence separately and leave kept and skipped queries alone")
private func fakingReplacements() throws {
    let rules = try EmbedRules([
        EmbedRule(site: "x.com", host: "fix.test"),
        EmbedRule(site: "keep.test", host: "other.test", keepQuery: true),
    ], trackingMode: .fake)
    let text = "https://x.com/p?q=a <https://x.com/skip?q=z> https://keep.test/v?q=z "
        + "https://x.com/clean https://x.com/p?q=a"
    var queries: [String] = []
    let message = try #require(EmbedContent(text, rules: rules).replacement { query in
        queries.append(query)
        return FakeQuery.apply(to: query) { _ in queries.count }
    })
    #expect(queries == ["?q=a", "?q=a"])
    let expected = "https://fix.test/p?q=b <https://x.com/skip?q=z> https://other.test/v?q=z "
        + "https://fix.test/clean https://fix.test/p?q=c"
    #expect(message.text == expected)
    #expect(message.hasTrackingJunk)
    #expect(!message.suppressPreviews)
}

@Test("A replacement preserves punctuation and the exact scalar bytes around a fixed link")
private func scalarReplacement() throws {
    let prefix = "👩‍💻\r\n\u{0600}"
    let path = "/\u{301}e\u{301}/%2f(a)[b]"
    let suffix = "]).,!\u{00A0}尾\u{301}"
    let source = prefix + "https://x.com" + path + "?q=z#fragment" + suffix
    let message = try #require(EmbedContent(source, rules: .previousDefaults).replacement { _ in "?q=a" })
    let expected = prefix + "https://fxtwitter.com" + path + "?q=a" + suffix
    #expect(message.text.utf8.elementsEqual(expected.utf8))
}

@Test("Both delivery modes use the production query faker in fake mode")
private func productionFakeQuery() throws {
    let content = EmbedContent("https://x.com/p?key=aA0_%2F&flag#remove", rules: .previousDefaults)
    let reply = try #require(content.reply())
    let replacement = try #require(content.replacement())
    for message in [reply, replacement] {
        #expect(message.text.wholeMatch(of: #/https:\/\/fxtwitter\.com\/p\?key=[a-z][A-Z][0-9]_%2F&flag/#) != nil)
        #expect(message.hasTrackingJunk)
    }
}

@Test("Redaction draws are independent of embed mode", arguments: [false, true])
private func independentRedactionDraws(replace: Bool) throws {
    let matcher = Matcher(terms: [MatchTerm(text: "word")])
    var draws = [0, 1, 99, 0, 0].makeIterator()
    var bounds: [Int] = []
    func redact(_ text: String) throws -> String {
        try Redaction.apply(to: text, using: matcher, styles: ["A", "B"]) { bound in
            bounds.append(bound)
            let next = draws.next()
            return try #require(next)
        }.text
    }

    let censored = try redact("word https://x.com/p?q=aA0 word")
    #expect(censored == "`B` https://x.com/p?q=aA0 word")
    let content = EmbedContent(censored, rules: .previousDefaults)
    func fake(_ query: String) -> String {
        FakeQuery.apply(to: query) { _ in 2 }
    }
    let message = try #require(replace ? content.replacement(fakingQuery: fake) : content.reply(fakingQuery: fake))
    let fixed = "https://fxtwitter.com/p?q=cC2"
    #expect(message.text == (replace ? "`B` \(fixed) word" : fixed))
    #expect(try redact("word") == "`A`")
    #expect(bounds == [100, 2, 100, 100, 2])
    #expect(draws.next() == nil)
}
