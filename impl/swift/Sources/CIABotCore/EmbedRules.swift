package struct EmbedRule: Equatable, Sendable {
    package enum ValidationError: Error, Equatable {
        case invalidSite
        case invalidHost
        case hostUnderSite
    }

    package let site: String
    package let host: String
    package let keepQuery: Bool

    package init(site: String, host: String, keepQuery: Bool = false) throws(ValidationError) {
        self.site = try Self.normalizedSite(site)
        guard let host = Self.domain(host, droppingWWW: false) else { throw .invalidHost }
        guard !Self.covers(host, site: self.site) else { throw .hostUnderSite }
        self.host = host
        self.keepQuery = keepQuery
    }

    package static func normalizedSite(_ input: String) throws(ValidationError) -> String {
        guard let site = domain(input, droppingWWW: true) else { throw .invalidSite }
        return site
    }

    private static func domain(_ input: String, droppingWWW: Bool) -> String? {
        var value = input.trimmingUnicodeWhitespace().lowercased().unicodeScalars[...]
        for scheme in ["https://", "http://"] where value.starts(with: scheme.unicodeScalars) {
            value = value.dropFirst(scheme.utf8.count)
            break
        }
        value = value.prefix { $0 != "/" }
        if droppingWWW && value.starts(with: "www.".unicodeScalars) {
            value = value.dropFirst(4)
        }
        let domain = String(value)
        let pattern = #/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+/#
            .matchingSemantics(.unicodeScalar)
        guard domain.utf8.count <= 253, domain.wholeMatch(of: pattern) != nil else { return nil }
        return domain
    }

    fileprivate static func covers(_ host: String, site: String) -> Bool {
        host == site || host.utf8.suffix(site.utf8.count + 1).elementsEqual(("." + site).utf8)
    }
}

/// A server's validated embed-fix rules in configuration order.
package struct EmbedRules: Sendable {
    package enum ValidationError: Error, Equatable {
        case tooManyRules
        case duplicateSite(String)
    }

    package let all: [EmbedRule]

    package init(_ rules: [EmbedRule]) throws(ValidationError) {
        guard rules.count <= 20 else { throw .tooManyRules }
        var sites: Set<String> = []
        for rule in rules {
            guard sites.insert(rule.site).inserted else { throw .duplicateSite(rule.site) }
        }
        all = rules
    }

    package static let defaults = try! Self([
        EmbedRule(site: "instagram.com", host: "kkinstagram.com"),
        EmbedRule(site: "twitter.com", host: "fxtwitter.com"),
        EmbedRule(site: "x.com", host: "fxtwitter.com"),
        EmbedRule(site: "tiktok.com", host: "tnktok.com"),
        EmbedRule(site: "reddit.com", host: "rxddit.com"),
        EmbedRule(site: "bsky.app", host: "bskx.app"),
    ])

    func matching(host: String) -> EmbedRule? {
        all.lazy.filter { EmbedRule.covers(host, site: $0.site) }
            .max { $0.site.utf8.count < $1.site.utf8.count }
    }
}
