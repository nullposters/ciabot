import Testing

@testable import CIABotCore

@Test("Facebook content routes accept Reels, mobile shares and page videos", arguments: [
    "/reel/123456789", "/reels/AbC_123-xy/", "/share/r/1AbCd/",
    "/share/v/1EfGh", "/share/p/1IjKl/", "/share/1MnOp/",
    "/Some.Page/videos/123456789/", "/Some.Page/videos/a-video-title/123456789",
    "/Some.Page/videos/pcb.123456789/987654321/",
])
private func facebookContentRoute(path: String) {
    for host in ["facebook.com", "www.facebook.com", "m.facebook.com", "mobile.facebook.com",
                 "mbasic.facebook.com", "web.facebook.com"] {
        #expect(FacebookLink.matches(host: host, path: path, query: ""))
    }
}

@Test("Facebook short links require a single token", arguments: ["fb.watch", "www.fb.watch"])
private func facebookShortLink(host: String) {
    #expect(FacebookLink.isShortHost(host))
    #expect(FacebookLink.matches(host: host, path: "/Ab-12_cd/", query: "?t=8"))
    for path in ["", "/", "//Ab", "/Ab//", "/l.php", "/a/b", "/..", "/%2Fhost"] {
        #expect(!FacebookLink.matches(host: host, path: path, query: "?u=https://example.org"))
    }
}

@Test("Facebook watch and video.php links require one numeric video ID", arguments: [
    "/watch", "/watch/", "/video.php",
])
private func facebookWatchLink(path: String) {
    #expect(FacebookLink.matches(host: "m.facebook.com", path: path, query: "?t=10&v=12345"))
    for query in ["", "?", "?view=123", "?ref=v=123", "?v=", "?v=۱۲", "?v=1/2",
                  "?v=1&v=2", "?v&v=1", "?v=https://example.org"] {
        #expect(!FacebookLink.matches(host: "m.facebook.com", path: path, query: query))
    }
}

@Test("Facebook navigation, outbound shares and malformed paths are skipped", arguments: [
    "/", "/reel/", "/reels", "/reels/feed/", "/reels/create/", "/reels/audio/",
    "/reel//1", "/reel/1//", "/reel/1/more", "/reel/..", "/reel/%2Fhost",
    "/share", "/share/r/", "/share/v", "/share/p/", "/share/q/123", "/share//123",
    "/l.php", "/l.php/videos/123", "/sharer/sharer.php", "/dialog/share", "/profile.php", "/videos",
    "/pages/videos", "/Some.Page/videos/today", "/../videos/123", "/watch/else",
])
private func unrelatedFacebookRoute(path: String) {
    #expect(!FacebookLink.matches(host: "www.facebook.com", path: path, query: "?u=https://example.org"))
}

@Test("Only public Facebook content and short-link hosts qualify", arguments: [
    "l.facebook.com", "business.facebook.com", "facebook.com.", "facebook.com:443",
    "facebook.com.example.org", "badfacebook.com", "user@facebook.com", "facebοok.com",
    "fb.watch.example.org", "evil.fb.watch", "fb.watch:80", "fb.me",
])
private func unrelatedFacebookHost(host: String) {
    #expect(!FacebookLink.isShortHost(host))
    #expect(!FacebookLink.matches(host: host, path: "/reel/123", query: ""))
    #expect(!FacebookLink.matches(host: host, path: "/Ab12", query: ""))
}
