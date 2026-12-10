package enum MessageURL {
    // Consume the optional leading boundary separately so the capture has only the URL.
    private static var pattern: Regex<(Substring, Substring)> {
        #/(?:^|[^A-Za-z0-9_])([Hh][Tt][Tt][Pp][Ss]?:\/\/[^\p{White_Space}]+)/#
            .matchingSemantics(.unicodeScalar)
    }

    /// Tests the raw message for a URL, including URLs inside code spans.
    package static func containsURL(in text: String) -> Bool {
        text.firstMatch(of: pattern) != nil
    }

    /// Returns the raw URL spans in source order, including URLs inside code spans.
    package static func spans(in text: String) -> [ScalarSpan] {
        text.matches(of: pattern).map { match in
            let url = match.1
            return url.startIndex ..< url.endIndex
        }
    }
}
