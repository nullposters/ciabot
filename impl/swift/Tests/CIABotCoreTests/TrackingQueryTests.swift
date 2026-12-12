import Testing

@testable import CIABotCore

@Test("Removing tracking leaves other query fields byte-for-byte intact")
private func preservesRawFields() {
    let query = "?flag&UTM_source=one&v=a%26b%3dc+e&%66bClId&v=&igsh=two&v=e\u{301}==&utm_source="
    let expected = "?flag&v=a%26b%3dc+e&v=&v=e\u{301}=="
    #expect(TrackingQuery.cleaned(query, host: "example.org").utf8.elementsEqual(expected.utf8))
}

@Test("Click IDs and marketing tags are removed in any field position")
private func removesKnownTrackingKeys() {
    let keys = [
        "fbclid", "mibextid", "igsh", "igshid", "gclid", "dclid", "gclsrc", "gbraid", "wbraid",
        "srsltid", "msclkid", "twclid", "ttclid", "yclid", "li_fat_id", "mc_cid", "mc_eid",
        "_hsenc", "_hsmi", "_ga", "_gl", "utm%5Fcustom",
    ]
    let query = "?" + keys.joined(separator: "=&")
    #expect(TrackingQuery.cleaned(query, host: "example.org").isEmpty)
}

@Test("Leave functional, lookalike and opaque query fields untouched", arguments: [
    "", "?", "?flag&&", "?utm=one&xutm_medium=y&utmX_id=z&fbclid_extra=1&igshadow=2",
    "?s=20&t=10&si=3&_t=4&_r=5&share_id=6&utm%ZZ=7&%2566bclid=8",
    "?q=utm_source%3Dvalue%26fbclid%3Did&ref=a&page=2",
])
private func unchangedQuery(_ query: String) {
    #expect(TrackingQuery.cleaned(query, host: "example.org").utf8.elementsEqual(query.utf8))
}

@Test("Preserve empty fields around retained parameters")
private func emptyFields() {
    #expect(TrackingQuery.cleaned("?&a=&utm_medium=x&&b&", host: "example.org") == "?&a=&&b&")
    #expect(TrackingQuery.cleaned("?utm_campaign=x&&", host: "example.org").isEmpty)
}

@Test("Short share keys apply to the owning domain and its subdomains")
private func hostScopedKeys() {
    let shared = "?v=456&rdid=abc&share_url=encoded"
    #expect(TrackingQuery.cleaned(shared, host: "www.facebook.com") == "?v=456")
    #expect(TrackingQuery.cleaned(shared, host: "example.org") == shared)
    let query = "?s&T=token&%73i=id&t0=12&v=abc&_t=id&_r=1&share_id=tok"
    for host in ["x.com", "mobile.twitter.com"] {
        #expect(TrackingQuery.cleaned(query, host: host) == "?%73i=id&t0=12&v=abc&_t=id&_r=1&share_id=tok")
    }
    for host in ["youtu.be", "www.youtube.com"] {
        #expect(TrackingQuery.cleaned(query, host: host) == "?s&T=token&t0=12&v=abc&_t=id&_r=1&share_id=tok")
    }
    #expect(TrackingQuery.cleaned(query, host: "vm.tiktok.com") == "?s&T=token&%73i=id&t0=12&v=abc&share_id=tok")
    #expect(TrackingQuery.cleaned(query, host: "reddit.com") == "?s&T=token&%73i=id&t0=12&v=abc&_t=id&_r=1")
    for host in ["notx.com", "youtube.com.example.org", "nottiktok.com", "notreddit.com"] {
        #expect(TrackingQuery.cleaned(query, host: host) == query)
    }
}

@Test("Recognize social share fields only on the service that issues them")
private func socialShareFields() {
    let query = "?avpt=1&is_from_webapp=2&ref=x"
    #expect(TrackingQuery.cleaned(query, host: "www.instagram.com") == "?is_from_webapp=2&ref=x")
    #expect(TrackingQuery.cleaned(query, host: "www.tiktok.com") == "?avpt=1&ref=x")
    #expect(TrackingQuery.cleaned(query, host: "bsky.app") == "?avpt=1&is_from_webapp=2")
    #expect(TrackingQuery.cleaned(query, host: "example.org") == query)
}
