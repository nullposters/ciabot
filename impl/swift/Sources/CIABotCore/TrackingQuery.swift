import Foundation

package enum TrackingQuery {
    private static let trackingKeys: Set<String> = [
        "fbclid", "mibextid", "igsh", "igshid",
        "gclid", "dclid", "gclsrc", "gbraid", "wbraid", "srsltid",
        "msclkid", "twclid", "ttclid", "yclid", "li_fat_id",
        "mc_cid", "mc_eid", "_hsenc", "_hsmi", "_ga", "_gl",
    ]

    /// The query includes its leading question mark. Only keys are decoded for comparison.
    package static func cleaned(_ query: String, host: String) -> String {
        let scalars = query.unicodeScalars
        guard scalars.first == "?" else { return query }
        let fields = scalars.dropFirst().split(separator: "&", omittingEmptySubsequences: false)
        let kept = fields.filter { field in
            let rawKey = String(field.prefix { $0 != "=" })
            let key = (rawKey.removingPercentEncoding ?? rawKey).lowercased()
            return !isTracking(key, host: host)
        }
        guard kept.count != fields.count else { return query }
        guard kept.contains(where: { !$0.isEmpty }) else { return "" }
        return "?" + kept.map { String($0) }.joined(separator: "&")
    }

    private static func isTracking(_ key: String, host: String) -> Bool {
        if trackingKeys.contains(key) || key.utf8.starts(with: "utm_".utf8) { return true }
        func onSite(_ site: String) -> Bool { host == site || host.hasSuffix("." + site) }
        switch key {
        case "rdid", "share_url": return onSite("facebook.com") || onSite("fb.watch")
        case "s", "t": return onSite("twitter.com") || onSite("x.com")
        case "si": return onSite("youtube.com") || onSite("youtu.be")
        case "_t", "_r", "is_from_webapp": return onSite("tiktok.com")
        case "avpt": return onSite("instagram.com")
        case "ref": return onSite("bsky.app")
        case "share_id": return onSite("reddit.com")
        default: return false
        }
    }
}
