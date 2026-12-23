protocol DossierInterestEntry {
    var interest: String { get set }
    var valueProblem: String? { get }
}

package struct DossierExamples: Codable, Equatable, Sendable, DossierInterestEntry {
    package var interest: String
    package let examples: [String]

    var valueProblem: String? {
        guard (1...8).contains(examples.count) else { return "examples requires 1–8 entries." }
        guard examples.allSatisfy({ DossierInterests.validText($0, limit: 100) }) else {
            return "examples must have 1–100 characters without surrounding whitespace."
        }
        guard Set(examples.map { Array($0.utf8) }).count == examples.count else { return "examples contains a duplicate." }
        return nil
    }
}

package struct DossierReaction: Codable, Equatable, Sendable, DossierInterestEntry {
    package var interest: String
    package let reaction: String

    var valueProblem: String? {
        (try? ReactionValue(reaction))?.stored == reaction ? nil : "reaction must be an emoji or spelled word."
    }
}

package enum DossierInterests {
    package static let builtIn: [ScoringTopic] = [
        .init(name: "gaming", examples: ["video games", "playing games", "gaming", "boss fight"]),
        .init(name: "music", examples: ["music", "songs and albums", "concerts"]),
        .init(name: "movies and TV", examples: ["movies", "tv shows", "watching a series"]),
        .init(name: "anime", examples: ["anime", "manga"]),
        .init(name: "books", examples: ["books", "reading a novel"]),
        .init(name: "food", examples: ["food", "eating", "restaurants", "pasta and pizza"]),
        .init(name: "cooking", examples: ["cooking", "recipes", "baking", "made dinner from scratch"]),
        .init(name: "sports", examples: ["sports", "football match", "basketball game"]),
        .init(name: "fitness", examples: ["working out", "gym", "running"]),
        .init(name: "programming", examples: ["programming", "code", "software bugs"]),
        .init(name: "tech", examples: ["computers", "phones and gadgets", "technology", "internet and vpn"]),
        .init(name: "AI", examples: ["artificial intelligence", "chatbots", "machine learning"]),
        .init(name: "crypto", examples: ["crypto", "bitcoin", "blockchain"]),
        .init(name: "money", examples: ["money", "stocks and investing", "prices"]),
        .init(name: "work", examples: ["work", "my job", "boss and coworkers"]),
        .init(name: "school", examples: ["school", "homework", "exams"]),
        .init(name: "politics", examples: ["politics", "elections", "government", "senate passed a bill"]),
        .init(name: "news", examples: ["news", "current events"]),
        .init(name: "science", examples: ["science", "physics", "biology"]),
        .init(name: "space", examples: ["space", "rockets", "planets"]),
        .init(name: "conspiracy theories", examples: ["conspiracy theories", "cover-up", "aliens"]),
        .init(name: "weather", examples: ["weather", "rain", "forecast"]),
        .init(name: "travel", examples: ["travel", "vacation", "flights"]),
        .init(name: "cars", examples: ["cars", "driving"]),
        .init(name: "pets", examples: ["pets", "cats", "dogs"]),
        .init(name: "memes", examples: ["memes", "jokes"]),
        .init(name: "art", examples: ["art", "drawing", "design"]),
        .init(name: "health", examples: ["health", "doctor", "sleep", "feeling tired or sick"]),
        .init(name: "dating", examples: ["dating", "relationships"]),
        .init(name: "languages", examples: ["languages", "grammar", "translation"]),
        .init(name: "history", examples: ["history", "ancient times", "wars"]),
    ]

    private static let builtInIDs = Set(builtIn.map { $0.name.unicodeScalars.map(\.simpleLowercase) })

    package static func all(_ custom: [String], examples: [DossierExamples] = []) -> [ScoringTopic] {
        builtIn + custom.map { name in
            let configured = examples.first { $0.interest.utf8.elementsEqual(name.utf8) }
            return ScoringTopic(name: name, examples: configured?.examples ?? [name])
        }
    }

    static func validText(_ text: String, limit: Int) -> Bool {
        let scalars = text.unicodeScalars
        return (1...limit).contains(scalars.count) && scalars.first?.properties.isWhitespace == false
            && scalars.last?.properties.isWhitespace == false
    }

    /// Resolve after reading the new interest list, including entries carried over from earlier imports.
    static func resolve<Entry: DossierInterestEntry>(
        _ entries: [Entry], key: String, names: [String], rejectsBuiltIns: Bool,
        sourceRows: [Int]?, problems: inout [String], skipped: inout [String]
    ) -> [Entry] {
        guard !entries.isEmpty else { return [] }
        var indices: [[Unicode.Scalar]: Int] = [:]
        for (index, name) in names.enumerated() {
            indices[name.unicodeScalars.map(\.simpleLowercase)] = index
        }
        var byIndex: [Int: Entry] = [:]
        var seen: Set<[Unicode.Scalar]> = []
        for (index, var entry) in entries.enumerated() {
            let identity = entry.interest.unicodeScalars.map(\.simpleLowercase)
            let path = "\(key)[\(sourceRows?[index] ?? (index + 1))]"
            if !validText(entry.interest, limit: 40) { problems.append("\(path).interest needs 1–40 characters without surrounding whitespace.") }
            if let problem = entry.valueProblem { problems.append("\(path).\(problem)") }
            if !seen.insert(identity).inserted { problems.append("\(path) repeats an interest.") }
            if rejectsBuiltIns && builtInIDs.contains(identity) {
                problems.append("\(path) cannot override a built-in interest's examples.")
            } else if let position = indices[identity] {
                entry.interest = names[position]
                byIndex[position] = entry
            } else {
                skipped.append("\(key): unknown interest \(entry.interest)")
            }
        }
        return names.indices.compactMap { byIndex[$0] }
    }

    package static func isValid(_ custom: [String]) -> Bool {
        guard custom.count <= 20 else { return false }
        var names = builtInIDs
        return custom.allSatisfy { name in
            validText(name, limit: 40) && names.insert(name.unicodeScalars.map(\.simpleLowercase)).inserted
        }
    }

    package static func closest(_ names: [String], scores: [String: Double]) -> String? {
        closest(names.compactMap { name in scores[name].map { (name, $0) } })
    }

    private static func closest(_ scores: [(String, Double)]) -> String? {
        var best: (name: String, score: Double)?
        for (name, score) in scores {
            if score >= 0.35, score > (best?.score ?? -.infinity) {
                best = (name, score)
            }
        }
        return best?.name
    }

    package static func classify(_ text: TopicText, custom: [String], examples: [DossierExamples] = [], model: TopicScoring) -> (scored: Bool, interest: String?) {
        let topics = all(custom, examples: examples)
        guard let scores = model.orderedScores(for: text, topics: topics) else { return (false, nil) }
        return (true, closest(scores))
    }
}
