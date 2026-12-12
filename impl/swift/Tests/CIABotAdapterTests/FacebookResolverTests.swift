import Foundation
import Testing

@testable import CIABot

@Test("Facebook share redirects are cleaned before each request and both yt-dlp invocations")
private func resolveFacebookVideo() async throws {
    let resolver = FacebookResolver { url, timeout in
        #expect(timeout > 0 && timeout <= 4)
        switch url.absoluteString {
        case "https://fb.watch/AbC/":
            return "https://m.facebook.com/share/r/1Def/?fbclid=removed#fragment"
        case "https://m.facebook.com/share/r/1Def/":
            return "/reels/12345/?t=10&mibextid=removed&rdid=abc&share_url=https%3A%2F%2Ffacebook.com%2Fshare%2Fr%2Fabc#fragment"
        default:
            Issue.record("Unexpected redirect request to \(url)")
            throw LocalVideoFetcher.Failure.failed
        }
    }
    let video = Data("0123ftypmp42".utf8)
    let fetcher = LocalVideoFetcher(resolver: resolver) { args, _, _ in
        #expect(args.suffix(2) == ["--", "https://m.facebook.com/reel/12345/?t=10"])
        #expect(args.contains("default,-generic"))
        if args.contains("-J") {
            return Data(#"{"formats":[{"protocol":"https","format_id":"mp4","ext":"mp4"}]}"#.utf8)
        }
        return video
    }
    #expect(try await fetcher.fetch("https://fb.watch/AbC/?utm_source=app", limit: 128).bytes == video)
}

@Test("Facebook share redirect destinations require a recognized HTTPS content URL", arguments: [
    "http://www.facebook.com/reel/123", "//facebook.com.example.com/reel/123",
    "https://l.facebook.com/reel/123", "https://www.facebook.com:8443/reel/123",
    "https://user@facebook.com/reel/123", "https://facebook.com/l.php?u=https://example.com",
    "/login/?next=/reel/123", "/sharer.php?u=https://example.com", "/watch/?t=10", "/reel/123abc", "",
])
private func rejectFacebookRedirect(location: String) async {
    let resolver = FacebookResolver { url, _ in
        #expect(url.absoluteString == "https://www.facebook.com/share/v/AbCd/")
        return location
    }
    await #expect(throws: LocalVideoFetcher.Failure.noVideo) {
        try await resolver.resolve("https://www.facebook.com/share/v/AbCd/", until: .now + .seconds(5))
    }
}

@Test("Facebook share links resolve to public watch and post permalinks", arguments: [
    "/watch/?v=12345", "/Some.Page/posts/pfbidAb123", "/groups/books/permalink/123/",
    "/permalink.php?story_fbid=pfbidAb123&id=45",
])
private func facebookShareLanding(path: String) async throws {
    let resolver = FacebookResolver { _, _ in path }
    #expect(try await resolver.resolve("https://facebook.com/share/p/AbCd/", until: .now + .seconds(5))
            == "https://facebook.com" + path)
}

@Test("Facebook share redirects stop on repeated URLs and at the third request")
private func boundedFacebookRedirects() async {
    actor Redirects {
        var seen: [String] = []
        func next(_ url: URL, loop: Bool) -> String {
            seen.append(url.absoluteString)
            return loop ? "/share/first/?utm_id=repeat" : "/share/r/\(seen.count)"
        }
    }
    for loop in [true, false] {
        let calls = Redirects()
        let resolver = FacebookResolver { url, _ in await calls.next(url, loop: loop) }
        await #expect(throws: LocalVideoFetcher.Failure.noVideo) {
            try await resolver.resolve("https://facebook.com/share/first/", until: .now + .seconds(5))
        }
        #expect(await calls.seen.count == (loop ? 1 : 3))
    }
}

@Test("Missing yt-dlp, expired deadlines and direct video URLs issue no redirect requests")
private func skipFacebookRedirects() async throws {
    let resolver = FacebookResolver { _, _ in
        Issue.record("Unexpected network request")
        throw LocalVideoFetcher.Failure.failed
    }
    let share = "https://www.facebook.com/share/r/AbCD"
    for unavailable in ["disabled", FileManager.default.temporaryDirectory.path] {
        await #expect(throws: LocalVideoFetcher.Failure.unavailable) {
            try await LocalVideoFetcher(executable: unavailable, resolver: resolver).fetch(share, limit: 128)
        }
    }
    await #expect(throws: LocalVideoFetcher.Failure.timeout) {
        try await resolver.resolve(share, until: .now - .seconds(1))
    }
    #expect(try await resolver.resolve("https://facebook.com/reels/123/", until: .now + .seconds(5))
            == "https://facebook.com/reel/123/")
    let other = "https://example.com/share/r/123"
    #expect(try await resolver.resolve(other, until: .now + .seconds(5)) == other)
}
