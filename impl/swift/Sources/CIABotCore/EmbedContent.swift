/// Builds the Discord message body for an embed fix from the original or already-redacted text.
package struct EmbedContent: Sendable {
    package struct Candidate: Sendable {
        package let fallback: String?
        package let fetchURL: String?
    }

    package struct Message: Sendable {
        package let text: String
        package let candidates: [Candidate]
        package let suppressPreviews: Bool
        /// Delivery can send the configured sticker once this fix has been posted.
        package let hasTrackingJunk: Bool
    }

    private let source: String
    private let links: [EmbedLink]

    package init(_ text: String, rules: EmbedRules = .defaults) {
        source = text
        links = EmbedLinks.scan(in: text, rules: rules)
    }

    private var hasTrackingJunk: Bool {
        links.contains { $0.fix?.hasTrackingJunk == true }
    }

    package func reply(fakingQuery: (String) -> String = FakeQuery.apply(to:)) -> Message? {
        var selected: [EmbedLink.Fix] = []
        var allPreviewsCovered = true
        for link in links where link.canShowPreview {
            guard let fix = link.fix else {
                allPreviewsCovered = false
                continue
            }
            // URL paths and kept queries are byte-sensitive, including their Unicode spelling.
            if let index = selected.firstIndex(where: { $0.fixedURL.utf8.elementsEqual(fix.fixedURL.utf8) }) {
                // A tracked repeat of a clean short link adds a useful fallback if the upload fails.
                if selected[index].uploadOnly && !fix.uploadOnly { selected[index] = fix }
                continue
            }
            guard selected.count < 5 else {
                allPreviewsCovered = false
                continue
            }
            selected.append(fix)
        }

        guard !selected.isEmpty else { return nil }
        let candidates = selected.map {
            Candidate(fallback: $0.outgoingURL(fakingQuery: fakingQuery), fetchURL: $0.fetchURL)
        }
        return Message(text: candidates.compactMap(\.fallback).joined(separator: "\n"), candidates: candidates,
                       suppressPreviews: allPreviewsCovered, hasTrackingJunk: hasTrackingJunk)
    }

    package func replacement(fakingQuery: (String) -> String = FakeQuery.apply(to:)) -> Message? {
        let scalars = source.unicodeScalars
        var cursor = scalars.startIndex
        var body = ""
        for link in links {
            guard let url = link.fix?.outgoingURL(fakingQuery: fakingQuery) else { continue }
            body.unicodeScalars.append(contentsOf: scalars[cursor ..< link.span.lowerBound])
            body += url
            cursor = link.span.upperBound
        }

        guard cursor != scalars.startIndex else { return nil }
        body.unicodeScalars.append(contentsOf: scalars[cursor...])
        return Message(text: body, candidates: [], suppressPreviews: false, hasTrackingJunk: hasTrackingJunk)
    }
}

private extension EmbedLink.Fix {
    func outgoingURL(fakingQuery: (String) -> String) -> String? {
        guard !uploadOnly else { return nil }
        if case let .fake(query) = tracking { return fixedURL + fakingQuery(query) }
        return fixedURL
    }
}
