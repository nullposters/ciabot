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

    package static func all(_ custom: [String]) -> [ScoringTopic] {
        builtIn + custom.map { ScoringTopic(name: $0, examples: [$0]) }
    }

    package static func isValid(_ custom: [String]) -> Bool {
        guard custom.count <= 20 else { return false }
        var names = Set(builtIn.map { $0.name.unicodeScalars.map(\.simpleLowercase) })
        return custom.allSatisfy { name in
            let scalars = name.unicodeScalars
            return (1...40).contains(scalars.count) && scalars.first?.properties.isWhitespace == false
                && scalars.last?.properties.isWhitespace == false && names.insert(scalars.map(\.simpleLowercase)).inserted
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

    package static func classify(_ text: TopicText, custom: [String], model: TopicScoring) -> (scored: Bool, interest: String?) {
        let topics = all(custom)
        guard let scores = model.orderedScores(for: text, topics: topics) else { return (false, nil) }
        return (true, closest(scores))
    }
}
