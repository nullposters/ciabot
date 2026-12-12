import Testing

@testable import CIABotCore

@Test("Without any fixers, clean only tracked URLs, including roots, ports and IPv6")
private func cleanupWithoutRules() throws {
    let rules = try EmbedRules([])
    let original = """
        HTTP://Example.org?utm_campaign=one
        https://instagram.com/?igsh=token
        https://x.com:443/page?s=20&file=%2f#here
        http://[::1]:8080/p?utm_medium=app&k=e\u{301}&k=a%26b#x?fbclid=part-of-fragment
        """
    let expected = """
        HTTP://Example.org
        https://instagram.com/
        https://x.com:443/page?file=%2f#here
        http://[::1]:8080/p?k=e\u{301}&k=a%26b#x?fbclid=part-of-fragment
        """
    let content = EmbedContent(original, rules: rules)
    let reply = try #require(content.reply())
    #expect(reply.text.utf8.elementsEqual(expected.utf8))
    #expect(reply.hasTrackingJunk && reply.suppressPreviews)
    #expect(reply.candidates.compactMap(\.fetchURL).isEmpty)
    let replacement = try #require(content.replacement())
    #expect(replacement.text.utf8.elementsEqual(expected.utf8))
    #expect(EmbedContent(expected, rules: rules).replacement() == nil)
}

@Test("Removing an opaque tracking value leaves no stray character on the path")
private func trailingToken() {
    let content = EmbedContent("https://news.example/story?fbclid=abc_ and https://facebook.com/share/r/tok_")
    #expect(content.replacement()?.text == "https://news.example/story and https://facecot.com/share/r/tok_")
    #expect(content.reply()?.text == "https://news.example/story\nhttps://facecot.com/share/r/tok_")
}

@Test("Universal cleanup honors code, spoiler, angle and credential exclusions")
private func protectedTrackingLinks() throws {
    let protected = """
        `https://example.org/a?utm_source=hidden` ||https://facebook.com/reel/123?fbclid=a||
        <https://example.org/p?gclid=b> https://user@example.org/a?fbclid=c
        """
    #expect(EmbedContent(protected).reply() == nil)
    #expect(EmbedContent(protected).replacement() == nil)
    let content = EmbedContent(protected + " (https://example.org/test?fbclid=gone).")
    #expect(content.replacement()?.text == protected + " (https://example.org/test).")
    #expect(content.reply()?.suppressPreviews == false)
}

@Test("Selective cleaning keeps functional parameters for previews and source downloads")
private func selectiveEmbedCleanup() throws {
    let content = EmbedContent("""
        https://instagram.com/p/A?igsh=1&img_index=2
        https://instagram.com/p/A?img_index=2&igsh=2
        https://instagram.com/p/A?img_index=3
        https://www.facebook.com/watch/?v=42&mibextid=xx&t=20
        https://youtu.be/Ab?si=zz&t=12
        """)
    let message = try #require(content.reply { _ in
        Issue.record("Clean mode should never disguise a functional parameter")
        return ""
    })
    #expect(message.text == """
        https://kkinstagram.com/p/A?img_index=2
        https://kkinstagram.com/p/A?img_index=3
        https://facecot.com/watch/?v=42&t=20
        https://youtu.be/Ab?t=12
        """)
    #expect(message.candidates.compactMap(\.fetchURL) == [
        "https://instagram.com/p/A?img_index=2", "https://instagram.com/p/A?img_index=3",
        "https://www.facebook.com/watch/?v=42&t=20",
    ])
    #expect(message.hasTrackingJunk)
    let clean = EmbedContent("https://www.facebook.com/watch/?v=42&t=20")
    #expect(clean.replacement()?.hasTrackingJunk == false)
    #expect(clean.reply()?.hasTrackingJunk == false)
}

@Test("Short links can upload but should never echo unchanged URLs", arguments: [false, true])
private func facebookShortLinks(trackedFirst: Bool) throws {
    let clean = "https://fb.watch/short/"
    let tracked = clean + "?mibextid=token"
    #expect(EmbedContent(clean).replacement() == nil)
    #expect(EmbedContent(clean).reply()?.candidates.first?.fallback == nil)
    let content = EmbedContent(trackedFirst ? tracked + " " + clean : clean + " " + tracked)
    #expect(content.replacement()?.text == clean + " " + clean)
    let reply = try #require(content.reply())
    #expect(reply.text == clean)
    #expect(reply.candidates.compactMap(\.fetchURL) == [clean])
    #expect(reply.hasTrackingJunk)
}

@Test("Unrelated Facebook paths receive only universal cleanup unless a moderator selected a custom fixer")
private func facebookRules() throws {
    let url = "https://www.facebook.com/marketplace/item/123"
    #expect(EmbedContent(url).replacement() == nil)
    let content = EmbedContent(url + "?fbclid=token")
    #expect(content.replacement()?.text == url)
    #expect(content.reply()?.candidates.first?.fetchURL == nil)
    let custom = try EmbedRules([EmbedRule(site: "facebook.com", host: "custom.test", keepQuery: true)])
    #expect(EmbedContent(url + "?q=signed&fbclid=raw", rules: custom).replacement()?.text
        == "https://custom.test/marketplace/item/123?q=signed&fbclid=raw")
    #expect(EmbedContent("https://fb.watch/abc", rules: custom).reply() == nil)
    let legacy = try EmbedRules(EmbedRules.defaults.all, trackingMode: .fake)
    let watch = EmbedContent("https://facebook.com/watch/?v=123&fbclid=token", rules: legacy)
    #expect(watch.replacement()?.text == "https://facecot.com/watch/?v=123")
    #expect(watch.reply()?.candidates.first?.fetchURL == "https://facebook.com/watch/?v=123")
}
