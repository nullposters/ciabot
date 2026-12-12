/// A half-open range of Unicode scalar indices in the original message.
/// Slice it with `String(text.unicodeScalars[span])` to preserve boundaries inside a grapheme.
package typealias ScalarSpan = Range<String.Index>

package enum MessageSpans {
    /// Maximal non-whitespace runs outside the masks. Punctuation and emoji belong to their run.
    package static func words(in text: String) -> [ScalarSpan] {
        let scalars = text.unicodeScalars
        var cursor = scalars.startIndex
        var words: [ScalarSpan] = []
        for mask in masked(in: text) + [scalars.endIndex..<scalars.endIndex] {
            while cursor < mask.lowerBound {
                let start = cursor
                while cursor < mask.lowerBound, !scalars[cursor].properties.isWhitespace {
                    scalars.formIndex(after: &cursor)
                }
                if start < cursor { words.append(start..<cursor) }
                if cursor < mask.lowerBound { scalars.formIndex(after: &cursor) }
            }
            cursor = mask.upperBound
        }
        return words
    }

    /// Returns code spans in source order, including opening and closing backticks.
    package static func code(in text: String) -> [ScalarSpan] {
        let scalars = text.unicodeScalars
        var cursor = scalars.startIndex
        var spans: [ScalarSpan] = []
        while cursor < scalars.endIndex {
            guard scalars[cursor] == "`" else {
                scalars.formIndex(after: &cursor)
                continue
            }
            let opening = cursor
            repeat {
                scalars.formIndex(after: &cursor)
            } while cursor < scalars.endIndex && scalars[cursor] == "`"
            let delimiterLength = min(3, scalars.distance(from: opening, to: cursor))
            if let end = closingDelimiterEnd(in: scalars, after: cursor, length: delimiterLength) {
                spans.append(opening ..< end)
                cursor = end
            }
        }
        return spans
    }

    /// Returns the sorted union of code, raw URLs and Discord syntax.
    package static func masked(in text: String) -> [ScalarSpan] {
        let spans = code(in: text) + MessageURL.spans(in: text) + discord(in: text)
        var union: [ScalarSpan] = []
        for span in spans.sorted(by: { $0.lowerBound < $1.lowerBound }) {
            if let last = union.last, span.lowerBound <= last.upperBound {
                union[union.count - 1] = last.lowerBound ..< max(last.upperBound, span.upperBound)
            } else {
                union.append(span)
            }
        }
        return union
    }

    private static func closingDelimiterEnd(
        in scalars: String.UnicodeScalarView,
        after opening: String.Index,
        length: Int
    ) -> String.Index? {
        var runLength = 0
        var cursor = opening
        while cursor < scalars.endIndex {
            runLength = scalars[cursor] == "`" ? runLength + 1 : 0
            scalars.formIndex(after: &cursor)
            if runLength == length {
                return cursor
            }
        }
        return nil
    }

    private static func discord(in text: String) -> [ScalarSpan] {
        let pattern = #/<(?:@[!&]?[0-9]+|#[0-9]+|\/[^<>\n]+:[0-9]+|t:-?[0-9]+(?::[A-Za-z])?|a?:[A-Za-z0-9_]+:[0-9]+)>|@(?:everyone|here)/#
            .matchingSemantics(.unicodeScalar)
        let scalars = text.unicodeScalars
        return text.matches(of: pattern).compactMap { match in
            let span = match.range
            if scalars[span.lowerBound] == "@", span.upperBound < scalars.endIndex,
                scalars[span.upperBound].isMatchWord
            {
                return nil
            }
            return span
        }
    }
}
