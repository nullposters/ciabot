package struct EmbedLink: Sendable {
    package struct Fix: Sendable {
        /// The destination used for reply deduplication, before faking tracking values.
        package let fixedURL: String
        package let fetchURL: String?
        /// Includes the leading question mark when present.
        package let originalQuery: String
        package let hasTrackingJunk: Bool
    }

    /// Source indices after trailing punctuation has been removed.
    package let span: ScalarSpan
    package let canShowPreview: Bool
    package let fix: Fix?
}

package enum EmbedLinks {
    /// Returns every URL occurrence in source order, including those that have no fix.
    package static func scan(in text: String, rules: EmbedRules = .defaults) -> [EmbedLink] {
        let spans = MessageURL.spans(in: text)
        guard !spans.isEmpty else { return [] }
        let scalars = text.unicodeScalars
        var code = MessageSpans.code(in: text)[...]
        var spoilers = spoilerSpans(in: scalars, code: code)[...]
        return spans.map { raw in
            let start = raw.lowerBound
            let inCode = contains(start, in: &code)
            let inSpoiler = contains(start, in: &spoilers)
            let afterAngle = start > scalars.startIndex && scalars[scalars.index(before: start)] == "<"
            let canShowPreview = !inCode && !afterAngle
            let span = trimmed(raw, in: scalars)
            let fix = canShowPreview && !inSpoiler ? Self.fix(scalars[span], rules: rules) : nil
            return EmbedLink(span: span, canShowPreview: canShowPreview, fix: fix)
        }
    }

    private static func contains(_ index: String.Index, in spans: inout ArraySlice<ScalarSpan>) -> Bool {
        while let first = spans.first, first.upperBound <= index { spans.removeFirst() }
        return spans.first?.contains(index) == true
    }

    private static func spoilerSpans(
        in scalars: String.UnicodeScalarView, code: ArraySlice<ScalarSpan>
    ) -> [ScalarSpan] {
        var cursor = scalars.startIndex
        var remainingCode = code
        var opening: String.Index?
        var spans: [ScalarSpan] = []
        while cursor < scalars.endIndex {
            if let next = remainingCode.first, next.lowerBound == cursor {
                cursor = next.upperBound
                remainingCode.removeFirst()
                continue
            }
            let start = cursor
            scalars.formIndex(after: &cursor)
            if scalars[start] == "|", cursor < scalars.endIndex, scalars[cursor] == "|" {
                scalars.formIndex(after: &cursor)
                if let start = opening {
                    spans.append(start ..< cursor)
                    opening = nil
                } else {
                    opening = start
                }
            }
        }
        return spans
    }

    private static func trimmed(_ raw: ScalarSpan, in scalars: String.UnicodeScalarView) -> ScalarSpan {
        var extraParens = 0
        var extraBrackets = 0
        for scalar in scalars[raw] {
            switch scalar {
            case "(": extraParens -= 1
            case ")": extraParens += 1
            case "[": extraBrackets -= 1
            case "]": extraBrackets += 1
            default: break
            }
        }
        var end = raw.upperBound
        while end > raw.lowerBound {
            let last = scalars.index(before: end)
            switch scalars[last] {
            case ")" where extraParens > 0: extraParens -= 1
            case "]" where extraBrackets > 0: extraBrackets -= 1
            case ".", ",", ":", ";", "!", "?", "'", "\"", "*", "_", "~", ">": break
            default: return raw.lowerBound ..< end
            }
            end = last
        }
        return raw.lowerBound ..< end
    }

    private static func fix(_ url: Substring.UnicodeScalarView, rules: EmbedRules) -> EmbedLink.Fix? {
        // The stage 2 URL span always starts with an HTTP(S) scheme. Slice scalar boundaries
        // directly so paths and queries keep their exact spelling, including percent escapes.
        let afterScheme = url.drop(while: { $0 != ":" }).dropFirst(3)
        let resource = afterScheme.prefix { $0 != "#" }
        let authority = resource.prefix { $0 != "/" && $0 != "?" }
        guard !authority.contains(where: { $0 == "@" || $0 == ":" }) else { return nil }
        let rest = resource[authority.endIndex...]
        let path = rest.prefix { $0 != "?" }
        guard path.count > 1, let rule = rules.matching(host: String(authority).lowercased()) else { return nil }
        let query = rest[path.endIndex...]
        let originalQuery = String(query)
        let suffix = String(path) + (rule.keepQuery ? originalQuery : "")
        return EmbedLink.Fix(
            fixedURL: "https://" + rule.host + suffix,
            fetchURL: rule.upload ? "https://" + String(authority).lowercased() + suffix : nil,
            originalQuery: originalQuery,
            hasTrackingJunk: !rule.keepQuery && !query.dropFirst().isEmpty
        )
    }
}
