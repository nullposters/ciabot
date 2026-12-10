import Testing

@testable import CIABotCore

@Test("Match modes ignore case and surrounding Unicode whitespace")
private func matchModeParsing() throws {
    #expect(try MatchMode.parse(nil) == .word)
    #expect(try MatchMode.parse("\u{85}wOrD\u{A0}") == .word)
    #expect(try MatchMode.parse("  SuBsTrInG\n") == .substring)
    #expect(throws: MatchMode.InvalidName.self) { try MatchMode.parse("sub string") }
    #expect(throws: MatchMode.InvalidName.self) { try MatchMode.parse("\u{200B}word") }
}

@Test("Term normalization lowercases one scalar at a time and preserves decomposition")
private func termNormalization() {
    let term = MatchTerm(text: "\tİ E\u{301}\u{2003}\u{2028}ẞ\u{85}")
    #expect(term.normalizedScalars == Array("i e\u{301} ß".unicodeScalars))
    #expect(MatchTerm(text: "É").normalizedScalars != MatchTerm(text: "E\u{301}").normalizedScalars)
    #expect(MatchTerm(text: "\t\u{A0}").normalizedScalars.isEmpty)
    #expect(MatchTerm(text: "\u{200B}").normalizedScalars == ["\u{200B}"])
}

@Test("Code spans return original delimiters and leave unmatched runs as text")
private func codeSpanDelimiters() {
    let source = "😀 ``x ` y`` ````py\nÉ``` \u{200B}`\u{301}Z`\u{301}"
    let spans = MessageSpans.code(in: source)
    let expected = ["``x ` y``", "````py\nÉ```", "`\u{301}Z`"]
    #expect(spans.map { Array(source.unicodeScalars[$0]) } == expected.map { Array($0.unicodeScalars) })
    let unmatchedFence = "```plain ``x ` y``"
    #expect(MessageSpans.code(in: unmatchedFence).map { String(unmatchedFence.unicodeScalars[$0]) } == ["``x ` y``"])
    #expect(MessageSpans.code(in: "`unclosed").isEmpty)
}

@Test("URL spans use ASCII scheme boundaries and end at Unicode whitespace")
private func rawURLSpans() {
    let source = "xhttps://no _https://no éHTTPS://A\u{A0}https://\u{85} <http://B> `http://C`"
    let spans = MessageURL.spans(in: source)
    #expect(spans.map { String(source.unicodeScalars[$0]) } == ["HTTPS://A", "http://B>", "http://C`"])
    #expect(MessageURL.containsURL(in: "`http://C`"))
    #expect(!MessageURL.containsURL(in: "https://\u{2028}x"))
}

@Test("Matching masks merge overlapping syntax using original scalar boundaries")
private func matchingMasks() {
    let source = "é `https://x.test`<@42> @here\u{301} @everyone! <:C_1:2>\u{301} </a b:3> <t:-1:R>"
    let expected = ["`https://x.test`<@42>", "@everyone", "<:C_1:2>", "</a b:3>", "<t:-1:R>"]
    let spans = MessageSpans.masked(in: source)
    #expect(spans.map { Array(source.unicodeScalars[$0]) } == expected.map { Array($0.unicodeScalars) })
}
