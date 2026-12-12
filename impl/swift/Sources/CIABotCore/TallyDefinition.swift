package struct TallyDefinition: Sendable {
    package enum ValidationError: Error, Equatable {
        case invalidName
        case invalidWordCount
        case invalidWordLength
        case untrimmedWord
        case duplicateWord(String)
        case headerTooLong
        case invalidCooldown
        case invalidTopic(String)
    }

    package let name: String
    package let words: [MatchTerm]
    package let reaction: ReactionValue
    package let header: String
    package let cooldownSeconds: Int
    package let skipURLs: Bool
    package static let defaultTopicThreshold = 35
    package let topic: [String]
    package let topicThreshold: Int
    fileprivate let matcher: Matcher

    package init(
        name: String, words: [MatchTerm], reaction: String,
        header: String = "", cooldownSeconds: Int = 0, skipURLs: Bool = false,
        topic: [String] = [], topicThreshold: Int = Self.defaultTopicThreshold
    ) throws {
        guard name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) != nil else {
            throw ValidationError.invalidName
        }
        guard words.count <= 50, !words.isEmpty || !topic.isEmpty else {
            throw ValidationError.invalidWordCount
        }
        if let problem = Self.topicProblems(topic, threshold: topicThreshold).first {
            throw ValidationError.invalidTopic(problem)
        }
        var seen: Set<[Unicode.Scalar]> = []
        for word in words {
            let scalars = word.text.unicodeScalars
            guard (1 ... 100).contains(scalars.count) else {
                throw ValidationError.invalidWordLength
            }
            guard scalars.first?.properties.isWhitespace == false,
                scalars.last?.properties.isWhitespace == false
            else {
                throw ValidationError.untrimmedWord
            }
            // Compare simple lowercase scalars without normalizing spelling or considering mode.
            guard seen.insert(scalars.map(\.simpleLowercase)).inserted else {
                throw ValidationError.duplicateWord(word.text)
            }
        }
        let trimmedHeader = header.trimmingUnicodeWhitespace()
        guard trimmedHeader.unicodeScalars.count <= 200 else {
            throw ValidationError.headerTooLong
        }
        guard (0 ... 7 * 24 * 60 * 60).contains(cooldownSeconds) else {
            throw ValidationError.invalidCooldown
        }

        self.name = name
        self.words = words
        self.reaction = try ReactionValue(reaction)
        self.header = trimmedHeader
        self.cooldownSeconds = cooldownSeconds
        self.skipURLs = skipURLs
        self.topic = topic
        self.topicThreshold = topicThreshold
        matcher = Matcher(terms: words)
    }

    package static func topicProblems(_ topic: [String], threshold: Int) -> [String] {
        var problems: [String] = []
        if topic.count > 20 { problems.append("A topic can have at most 20 examples.") }
        if !(1...100).contains(threshold) { problems.append("The topic threshold must be from 1 to 100.") }
        var seen: Set<[UInt8]> = []
        for (index, example) in topic.enumerated() {
            let scalars = example.unicodeScalars
            if !(1...100).contains(scalars.count) || scalars.first?.properties.isWhitespace == true
                || scalars.last?.properties.isWhitespace == true {
                problems.append("Topic example \(index + 1) must have 1–100 characters without surrounding whitespace.")
            }
            if !seen.insert(Array(example.utf8)).inserted { problems.append("Duplicate topic example “\(example)”.") }
        }
        return problems
    }
}

/// A server's validated tallies in configuration order.
package struct TallyDefinitions: Sendable {
    package enum ValidationError: Error, Equatable {
        case tooManyTallies
        case duplicateName(String)
    }

    package let all: [TallyDefinition]

    package init(_ definitions: [TallyDefinition]) throws(ValidationError) {
        guard definitions.count <= 25 else { throw .tooManyTallies }
        var names: Set<String> = []
        for tally in definitions {
            guard names.insert(tally.name).inserted else { throw .duplicateName(tally.name) }
        }
        all = definitions
    }

    package static let defaults = try! Self([
        TallyDefinition(
            name: "js", words: [MatchTerm(text: "js", mode: .substring)], reaction: "🇧🇦🇩",
            header: "Biggest JS enjoyers", skipURLs: true
        )
    ])

    package func matching(in originalText: String, topicModel: TopicScoring = .off) -> [TallyDefinition] {
        let hasURL = all.contains(where: \.skipURLs) && MessageURL.containsURL(in: originalText)
        var matched: Set<String> = []
        var pending: [TallyDefinition] = []
        for tally in all where !(tally.skipURLs && hasURL) {
            if !tally.matcher.matches(in: originalText).isEmpty {
                matched.insert(tally.name)
            } else if !tally.topic.isEmpty {
                pending.append(tally)
            }
        }
        if !pending.isEmpty, topicModel.state == .ready {
            let topics = pending.map { ScoringTopic(name: $0.name, examples: $0.topic) }
            if let scores = topicModel.scores(for: TopicText(originalText), topics: topics) {
                for tally in pending {
                    if let score = scores[tally.name], score * 100 >= Double(tally.topicThreshold) {
                        matched.insert(tally.name)
                    }
                }
            }
        }
        return all.filter { matched.contains($0.name) }
    }
}
