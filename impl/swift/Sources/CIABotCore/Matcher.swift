package struct Matcher: Sendable {
    package struct Occurrence: Equatable, Sendable {
        /// The winning term's index in the original terms array.
        package let termIndex: Int
        package let span: ScalarSpan
    }

    private struct CompiledTerm: Sendable {
        let index: Int
        let scalars: [Unicode.Scalar]
        let needsLeadingBoundary: Bool
        let needsTrailingBoundary: Bool

        func matchEnd(in message: [Unicode.Scalar?], at start: Int) -> Int? {
            if needsLeadingBoundary, start > 0, message[start - 1]?.isMatchWord == true {
                return nil
            }

            var end = start
            for scalar in scalars {
                guard end < message.count, let actual = message[end] else { return nil }
                if scalar == " " {
                    guard actual.properties.isWhitespace else { return nil }
                    repeat {
                        end += 1
                    } while end < message.count && message[end]?.properties.isWhitespace == true
                } else {
                    guard actual == scalar else { return nil }
                    end += 1
                }
            }

            if needsTrailingBoundary, end < message.count, message[end]?.isMatchWord == true {
                return nil
            }
            return end
        }
    }

    private let terms: [CompiledTerm]

    package init(terms: [MatchTerm]) {
        self.terms = terms.enumerated().compactMap { index, term in
            let scalars = term.normalizedScalars
            guard let first = scalars.first, let last = scalars.last,
                MessageSpans.masked(in: term.text).isEmpty
            else {
                return nil
            }
            return CompiledTerm(
                index: index,
                scalars: scalars,
                needsLeadingBoundary: term.mode == .word && first.isMatchWord,
                needsTrailingBoundary: term.mode == .word && last.isMatchWord
            )
        }
    }

    /// Returns leftmost, longest nonoverlapping matches, with ties resolved by term order.
    package func matches(in text: String) -> [Occurrence] {
        guard !terms.isEmpty, !text.isEmpty else { return [] }

        let source = text.unicodeScalars
        let indices = Array(source.indices) + [source.endIndex]
        var masks = MessageSpans.masked(in: text)[...]
        // A nil scalar is masked. It ends a word without matching any term scalar.
        let message = zip(indices, source).map { index, scalar -> Unicode.Scalar? in
            while let mask = masks.first, mask.upperBound <= index {
                masks.removeFirst()
            }
            if masks.first?.contains(index) == true { return nil }
            return scalar.simpleLowercase
        }

        var occurrences: [Occurrence] = []
        var start = 0
        while start < message.count {
            var bestEnd = start
            var bestTermIndex: Int?
            if message[start] != nil {
                for term in terms {
                    if let end = term.matchEnd(in: message, at: start), end > bestEnd {
                        bestTermIndex = term.index
                        bestEnd = end
                    }
                }
            }

            if let bestTermIndex {
                occurrences.append(Occurrence(
                    termIndex: bestTermIndex,
                    span: indices[start] ..< indices[bestEnd]
                ))
                start = bestEnd
            } else {
                start += 1
            }
        }
        return occurrences
    }
}
