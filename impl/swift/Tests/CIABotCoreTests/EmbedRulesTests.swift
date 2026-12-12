import Testing

@testable import CIABotCore

struct EmbedFixtureRule: Decodable, Sendable, CustomTestStringConvertible {
    let site: String
    let host: String
    let keepQuery: Bool?
    let upload: Bool?

    enum CodingKeys: String, CodingKey {
        case site, host, upload
        case keepQuery = "keep_query"
    }

    var testDescription: String { site }

    func validated() throws -> EmbedRule {
        try EmbedRule(site: site, host: host, keepQuery: keepQuery ?? false, upload: upload ?? false)
    }
}

private struct EmbedRulesFixture: Decodable {
    struct InputCase: Decodable, Sendable, CustomTestStringConvertible {
        let name: String
        let value: String
        let site: String?
        let want: String?
        let invalid: Bool?

        var testDescription: String { name }
    }

    let defaultRules: [EmbedFixtureRule]
    let sites: [InputCase]
    let hosts: [InputCase]

    enum CodingKeys: String, CodingKey {
        case defaultRules = "default_rules"
        case sites, hosts
    }

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("embed.json", as: Self.self)
        try #require(!fixture.defaultRules.isEmpty, "embed.json has no default rules")
        try #require(!fixture.sites.isEmpty, "embed.json has no site cases")
        try #require(!fixture.hosts.isEmpty, "embed.json has no host cases")
        return fixture
    }
}

@Test("Shared embed defaults", arguments: try EmbedRulesFixture.load().defaultRules)
private func defaultRules(_ fixture: EmbedFixtureRule) throws {
    let defaults = EmbedRules.defaults.all
    let expectedSites = try EmbedRulesFixture.load().defaultRules.map(\.site)
    #expect(EmbedRules.previousDefaults.all.map(\.site) == expectedSites)
    #expect(defaults.map(\.site) == expectedSites + ["facebook.com"])
    let rule = try #require(defaults.first { $0.site == fixture.site })
    #expect(rule.host == fixture.host)
    let keepQuery = try #require(fixture.keepQuery as Bool?)
    #expect(rule.keepQuery == keepQuery)
    let upload = try #require(fixture.upload as Bool?)
    #expect(rule.upload == upload)
}

@Test("Shared embed sites", arguments: try EmbedRulesFixture.load().sites)
private func sharedSite(_ fixture: EmbedRulesFixture.InputCase) throws {
    if fixture.invalid == true {
        try #require(fixture.want == nil)
        #expect(throws: EmbedRule.ValidationError.invalidSite) { try EmbedRule.normalizedSite(fixture.value) }
    } else {
        let expected = try #require(fixture.want)
        #expect(try EmbedRule.normalizedSite(fixture.value) == expected)
    }
}

@Test("Shared embed hosts", arguments: try EmbedRulesFixture.load().hosts)
private func sharedHost(_ fixture: EmbedRulesFixture.InputCase) throws {
    let site = try #require(fixture.site)
    if fixture.invalid == true {
        try #require(fixture.want == nil)
        #expect(throws: EmbedRule.ValidationError.self) { try EmbedRule(site: site, host: fixture.value) }
    } else {
        let expected = try #require(fixture.want)
        #expect(try EmbedRule(site: site, host: fixture.value).host == expected)
    }
}

@Test("Embed rule lists allow zero through 20 rules and require unique normalized sites")
private func ruleLimits() throws {
    #expect(try EmbedRules([]).all.isEmpty)
    let rules = try (1...20).map { try EmbedRule(site: "site\($0).example", host: "fix.test") }
    #expect(try EmbedRules(rules).all == rules)
    let extra = try EmbedRule(site: "extra.test", host: "fix.test")
    #expect(throws: EmbedRules.ValidationError.tooManyRules) { try EmbedRules(rules + [extra]) }
    let sameSite = try EmbedRule(site: "\u{2003}HTTP://WWW.SITE1.EXAMPLE/a\u{85}", host: "elsewhere.test")
    #expect(throws: EmbedRules.ValidationError.duplicateSite("site1.example")) {
        try EmbedRules([sameSite, rules[0]])
    }
}

@Test("Domain limits apply to the stored domain, including each label")
private func domainLimits() throws {
    let label = String(repeating: "a", count: 63)
    let longest = [label, label, label, String(repeating: "b", count: 61)].joined(separator: ".")
    #expect(try EmbedRule.normalizedSite("www." + longest) == longest)
    for invalid in [longest + "c", "hi-.test", ".a.test", "a.test.", "a.test?x=1", "é.test"] {
        #expect(throws: EmbedRule.ValidationError.invalidSite) { try EmbedRule.normalizedSite(invalid) }
    }
    #expect(try EmbedRule(site: "news.example.com", host: "example.com").host == "example.com")
}

@Test("Every URL reports preview eligibility even in spoilers or without a matching rule")
private func previewEligibility() {
    let text = "`https://x.com/code` <https://x.com/angle> ||a `||` https://x.com/spoiler|| "
        + "https://other.test/a https://x.com/?root=1 || https://x.com/open?s=20"
    let links = EmbedLinks.scan(in: text)
    #expect(links.map(\.canShowPreview) == [false, false, true, true, true, true])
    #expect(links.map { $0.fix?.fixedURL } == [nil, nil, nil, nil, nil, "https://fxtwitter.com/open"])
    #expect(links.compactMap(\.fix).map(\.hasTrackingJunk) == [true])
}

@Test("Trimming preserves source ranges and removes only surplus closing brackets")
private func trimmedSpans() {
    let text = "\u{0600}https://x.com/a(b)[c]]).:;!?'\",*_~> https://x.com/B[]!,…"
    let links = EmbedLinks.scan(in: text)
    let original = links.map { String(text.unicodeScalars[$0.span]) }
    #expect(original == ["https://x.com/a(b)[c]", "https://x.com/B[]!,…"])
    let fixedURLs = links.compactMap(\.fix).map(\.fixedURL)
    #expect(fixedURLs == ["https://fxtwitter.com/a(b)[c]", "https://fxtwitter.com/B[]!,…"])
}

@Test("The longest matching site wins and paths, queries and fragments use scalar boundaries")
private func originalURLParts() throws {
    let specific = try EmbedRule(site: "m.x.com", host: "specific.test", keepQuery: true)
    let shorter = try EmbedRule(site: "x.com", host: "short.test")
    let rules = try EmbedRules([specific, shorter], trackingMode: .fake)
    let path = "/\u{301}e\u{301}/%2f"
    let query = "?\u{301}v=Ab%3f?next"
    let raw = "HTTP://A.M.X.COM" + path + query + "#\u{301}frag"
    let text = "\u{0600}" + raw + "). https://X.com/post" + query + "#f https://x.com/p?#fragment"

    let links = EmbedLinks.scan(in: text, rules: rules)
    try #require(links.count == 3)
    let fixes = links.compactMap(\.fix)
    try #require(fixes.count == 3)
    #expect(String(text.unicodeScalars[links[0].span]).utf8.elementsEqual(raw.utf8))
    #expect(fixes[0].fixedURL.utf8.elementsEqual(("https://specific.test" + path + query).utf8))
    #expect(fixes[0].tracking == .none)
    #expect(fixes[1].fixedURL == "https://short.test/post")
    #expect(fixes[1].tracking == .fake(query))
    #expect(fixes[2].tracking == .none)
    #expect(fixes.map(\.hasTrackingJunk) == [false, true, false])
}

@Test("Root paths, lookalikes, ports and user info keep their previews")
private func unfixableLinks() {
    let text = "https://x.com#p https://x.com/?id=1 https://ax.com/p https://x.com.other/p "
        + "https://user@sub.x.com/p https://host:80.x.com/p"
    let links = EmbedLinks.scan(in: text)
    #expect(links.count == 6)
    #expect(links.allSatisfy { $0.canShowPreview && $0.fix == nil })
}
