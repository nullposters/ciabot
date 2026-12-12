package struct EmbedRule: Equatable, Sendable {
    package enum ValidationError: Error, Equatable {
        case invalidSite
        case invalidHost
        case hostUnderSite
    }

    package let site: String
    package let host: String
    package let keepQuery: Bool
    package let upload: Bool

    var usesFacebookFixer: Bool {
        site == EmbedRules.facebook.site && host == EmbedRules.facebook.host
    }

    package init(site: String, host: String, keepQuery: Bool = false, upload: Bool = false) throws(ValidationError) {
        try self.init(
            storedSite: Self.cleanedDomain(site, droppingWWW: true),
            storedHost: Self.cleanedDomain(host, droppingWWW: false), keepQuery: keepQuery, upload: upload
        )
    }

    /// Stored domains already had the moderator-input transformations applied.
    init(storedSite site: String, storedHost host: String, keepQuery: Bool, upload: Bool = false) throws(ValidationError) {
        guard Self.isDomain(site) else { throw .invalidSite }
        guard Self.isDomain(host) else { throw .invalidHost }
        guard !Self.covers(host, site: site) else { throw .hostUnderSite }
        self.site = site
        self.host = host
        self.keepQuery = keepQuery
        self.upload = upload
    }

    package static func normalizedSite(_ input: String) throws(ValidationError) -> String {
        let site = cleanedDomain(input, droppingWWW: true)
        guard isDomain(site) else { throw .invalidSite }
        return site
    }

    package static func normalizedHost(_ input: String) throws(ValidationError) -> String {
        let host = cleanedDomain(input, droppingWWW: false)
        guard isDomain(host) else { throw .invalidHost }
        return host
    }

    private static func cleanedDomain(_ input: String, droppingWWW: Bool) -> String {
        var value = input.trimmingUnicodeWhitespace().lowercased().unicodeScalars[...]
        for scheme in ["https://", "http://"] where value.starts(with: scheme.unicodeScalars) {
            value = value.dropFirst(scheme.utf8.count)
            break
        }
        value = value.prefix { $0 != "/" }
        if droppingWWW && value.starts(with: "www.".unicodeScalars) {
            value = value.dropFirst(4)
        }
        return String(value)
    }

    private static func isDomain(_ domain: String) -> Bool {
        let pattern = #/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+/#
            .matchingSemantics(.unicodeScalar)
        return domain.utf8.count <= 253 && domain.wholeMatch(of: pattern) != nil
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
    let trackingMode: TrackingMode

    package init(_ rules: [EmbedRule], trackingMode: TrackingMode = .clean) throws(ValidationError) {
        guard rules.count <= 20 else { throw .tooManyRules }
        var sites: Set<String> = []
        for rule in rules {
            guard sites.insert(rule.site).inserted else { throw .duplicateSite(rule.site) }
        }
        all = rules
        self.trackingMode = trackingMode
    }

    // Only upgrade an old guild when its saved rules still exactly match this list.
    static let previousDefaults = try! Self([
        EmbedRule(site: "instagram.com", host: "kkinstagram.com", upload: true),
        EmbedRule(site: "twitter.com", host: "fxtwitter.com"),
        EmbedRule(site: "x.com", host: "fxtwitter.com"),
        EmbedRule(site: "tiktok.com", host: "tnktok.com"),
        EmbedRule(site: "reddit.com", host: "rxddit.com"),
        EmbedRule(site: "bsky.app", host: "bskx.app"),
    ], trackingMode: .fake)

    static let facebook = try! EmbedRule(site: "facebook.com", host: "facecot.com", upload: true)
    package static let defaults = try! Self(previousDefaults.all + [facebook])

    func matching(host: String, path: String, query: String) -> EmbedRule? {
        guard !path.isEmpty, path != "/" else { return nil }
        let rule = all.lazy.filter { EmbedRule.covers(host, site: $0.site) }
            .max { $0.site.utf8.count < $1.site.utf8.count }
        // A custom rule wins, even for fb.watch. Only the built-in fixer is path-restricted.
        if let rule, !rule.usesFacebookFixer { return rule }
        guard rule != nil || FacebookLink.isShortHost(host),
              FacebookLink.matches(host: host, path: path, query: query) else { return nil }
        return rule ?? all.first(where: \.usesFacebookFixer)
    }
}
