package struct TallyDefinition: Sendable {
    package enum ValidationError: Error, Equatable {
        case invalidName
        case invalidWordCount
        case invalidWordLength
        case untrimmedWord
        case duplicateWord(String)
        case headerTooLong
        case invalidCooldown
    }

    package let name: String
    package let words: [MatchTerm]
    package let reaction: ReactionValue
    package let header: String
    package let cooldownSeconds: Int
    package let skipURLs: Bool
    fileprivate let matcher: Matcher

    package init(
        name: String, words: [MatchTerm], reaction: String,
        header: String = "", cooldownSeconds: Int = 0, skipURLs: Bool = false
    ) throws {
        guard name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) != nil else {
            throw ValidationError.invalidName
        }
        guard (1 ... 50).contains(words.count) else {
            throw ValidationError.invalidWordCount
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
        matcher = Matcher(terms: words)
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

    package func matching(in originalText: String) -> [TallyDefinition] {
        let hasURL = all.contains(where: \.skipURLs) && MessageURL.containsURL(in: originalText)
        return all.filter { tally in
            !(tally.skipURLs && hasURL) && !tally.matcher.matches(in: originalText).isEmpty
        }
    }
}
