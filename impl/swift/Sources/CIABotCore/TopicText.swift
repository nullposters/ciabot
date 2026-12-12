package struct TopicText: Sendable {
    package struct Candidate: Equatable, Sendable {
        package let key: String
        package fileprivate(set) var spans: [ScalarSpan]
    }

    package let plainText: String
    package let wordCount: Int
    package let candidates: [Candidate]

    package init(_ text: String) {
        let scalars = text.unicodeScalars
        let words = MessageSpans.words(in: text)
        wordCount = words.count
        plainText = words.map { String(scalars[$0]) }.joined(separator: " ")
        var ordered: [Candidate] = []
        // String equality normalizes Unicode. A key here is an exact sequence of simple-lowercase scalars.
        var indexes: [[Unicode.Scalar]: Int] = [:]
        for word in words {
            let run = scalars[word]
            guard let first = run.firstIndex(where: \.isMatchWord),
                  let last = run.lastIndex(where: \.isMatchWord) else { continue }
            let span = first..<scalars.index(after: last)
            let key = scalars[span].map { $0 == "’" ? "'" : $0.simpleLowercase }
            let spelling = String(String.UnicodeScalarView(key))
            guard !Self.stopwords.contains(spelling), key.lazy.filter(\.isTopicLetter).prefix(3).count == 3 else { continue }
            if let index = indexes[key] {
                ordered[index].spans.append(span)
            } else {
                indexes[key] = ordered.count
                ordered.append(Candidate(key: spelling, spans: [span]))
            }
        }
        candidates = ordered
    }

    package static let stopwords = Set("""
        a about above after again against all also am an and any are aren't as at be because been before
        being below between both but by can can't cannot could couldn't did didn't do does doesn't doing
        don't down during each few for from further get gets getting got gonna gotta had hadn't has hasn't
        have haven't having he he'd he'll he's her here here's hers herself him himself his how how's i i'd
        i'll i'm i've if in into is isn't it it's its itself just let's like me more most much must mustn't
        my myself no nor not now of off on once only or other ought our ours ourselves out over own same
        shan't she she'd she'll she's should shouldn't so some such than that that's the their theirs them
        themselves then there there's these they they'd they'll they're they've this those through to too
        under until up us very was wasn't we we'd we'll we're we've were weren't what what's when when's
        where where's which while who who's whom why why's will with won't would wouldn't you you'd you'll
        you're you've your yours yourself yourselves yeah yes yep nope nah okay ok lol lmao lmfao rofl omg
        wtf idk imo imho tbh ngl fr btw rn smh haha hahaha hehe uh um hmm oh ah wow really actually
        literally thing things stuff something anything everything nothing someone anyone everyone guys dude
        bro one two still even ever never always maybe probably though thanks thank please sure right well
        good bad new old know think want wanna need make made say said see saw look going come came today
        tomorrow yesterday tonight time day week year im ive dont cant wont didnt doesnt isnt thats
        """.split(whereSeparator: \.isWhitespace).map(String.init))
}

private extension Unicode.Scalar {
    var isTopicLetter: Bool {
        switch properties.generalCategory {
        case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter: true
        default: false
        }
    }
}
