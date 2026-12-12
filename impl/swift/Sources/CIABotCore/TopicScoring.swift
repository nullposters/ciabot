import Foundation

package struct ScoringTopic: Sendable, Equatable {
    package let name: String
    package let examples: [String]

    package init(name: String, examples: [String]) {
        self.name = name
        self.examples = examples
    }
}

package struct TopicScoring: Sendable {
    package enum State: Equatable, Sendable, CustomStringConvertible {
        case ready
        case unavailable(String)

        package var description: String {
            switch self {
            case .ready: "ready"
            case .unavailable(let reason): reason
            }
        }
    }

    package let isConfigured: Bool
    private let currentState: @Sendable () -> State
    private let similarities: @Sendable (String, [String]) -> [Double]?
    package var state: State { currentState() }

    package static let off = Self(isConfigured: false, state: { .unavailable("off") }, similarities: { _, _ in nil })

    /// The local encoder waits synchronously for a subprocess. Leave Swift's cooperative
    /// workers free to finish database transactions and process changes during inference.
    func perform<Result: Sendable>(_ work: @escaping @Sendable () -> Result) async -> Result {
        guard isConfigured else { return work() }
        return await withCheckedContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                continuation.resume(returning: work())
            }
        }
    }

    package init(isConfigured: Bool = true, state: @escaping @Sendable () -> State,
                 similarities: @escaping @Sendable (String, [String]) -> [Double]?) {
        self.isConfigured = isConfigured
        currentState = state
        self.similarities = similarities
    }

    package init(state: @escaping @Sendable () -> State, embed: @escaping @Sendable ([String]) -> [[Double]]?) {
        self.init(state: state) { text, examples in
            guard let vectors = embed([text] + examples), vectors.count == examples.count + 1,
                  let reference = vectors.first else { return nil }
            var scores: [Double] = []
            for other in vectors.dropFirst() {
                guard let similarity = Self.cosine(reference, other) else { return nil }
                scores.append(similarity)
            }
            return scores
        }
    }

    package func rankedKeywords(in text: TopicText) -> [TopicText.Candidate] {
        guard state == .ready, !text.candidates.isEmpty,
              let scores = similarities(text.plainText, text.candidates.map(\.key)),
              scores.count == text.candidates.count, scores.allSatisfy(\.isFinite) else { return [] }
        return text.candidates.indices.sorted {
            scores[$0] == scores[$1] ? $0 < $1 : scores[$0] > scores[$1]
        }.map { text.candidates[$0] }
    }

    /// Nil means the message could not be scored. The entire batch uses one message embedding.
    package func scores(for text: TopicText, topics: [ScoringTopic]) -> [String: Double]? {
        guard let scores = orderedScores(for: text, topics: topics) else { return nil }
        return Dictionary(scores, uniquingKeysWith: { _, latest in latest })
    }

    /// Keep separate entries for dossier names whose Unicode spellings compare equal in Swift.
    func orderedScores(for text: TopicText, topics: [ScoringTopic]) -> [(String, Double)]? {
        guard state == .ready, text.wordCount >= 2 else { return nil }
        let examples = topics.flatMap(\.examples)
        guard !examples.isEmpty else { return [] }
        guard let scores = similarities(text.plainText, examples), scores.count == examples.count,
              scores.allSatisfy(\.isFinite) else { return nil }
        var offset = 0
        var best: [(String, Double)] = []
        for topic in topics {
            let end = offset + topic.examples.count
            if let score = scores[offset..<end].max() { best.append((topic.name, score)) }
            offset = end
        }
        return best
    }

    private static func cosine(_ lhs: [Double], _ rhs: [Double]) -> Double? {
        guard lhs.count == rhs.count, !lhs.isEmpty else { return nil }
        var dot = 0.0, lhsNorm = 0.0, rhsNorm = 0.0
        for (a, b) in zip(lhs, rhs) {
            dot += a * b
            lhsNorm += a * a
            rhsNorm += b * b
        }
        let result = dot / (lhsNorm.squareRoot() * rhsNorm.squareRoot())
        return result.isFinite ? max(-1, min(1, result)) : nil
    }
}
