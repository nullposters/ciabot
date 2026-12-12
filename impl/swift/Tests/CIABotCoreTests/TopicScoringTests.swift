import Foundation
import Testing

@testable import CIABotCore

final class TopicRequests: @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [[String]] = []
    private var current: TopicScoring.State

    init(_ state: TopicScoring.State = .ready) { current = state }
    var state: TopicScoring.State { lock.withLock { current } }
    var requests: [[String]] { lock.withLock { recorded } }
    func set(_ value: TopicScoring.State) { lock.withLock { current = value } }
    func append(_ values: [String]) { lock.withLock { recorded.append(values) } }
}

@Suite private struct topicScoring {
    @Test func cosineAndReadiness() {
        let requests = TopicRequests(.unavailable("loading"))
        let model = TopicScoring(state: { requests.state }) { texts in
            requests.append(texts)
            return texts.map { text in
                switch text {
                case "coast", "lake": [20, 0]
                case "reverse": [-4, 0]
                case "side": [0, 2]
                default: [3, 0]
                }
            }
        }
        let topics = [ScoringTopic(name: "mixed", examples: ["reverse", "coast"]), ScoringTopic(name: "negative", examples: ["reverse"])]
        let text = TopicText("lake coast reverse side")
        #expect(model.rankedKeywords(in: text).isEmpty)
        #expect(model.scores(for: text, topics: topics) == nil)
        requests.set(.ready)
        #expect(model.scores(for: TopicText("coast"), topics: topics) == nil)
        #expect(requests.requests.isEmpty)
        #expect(model.rankedKeywords(in: TopicText("coast")).map(\.key) == ["coast"])
        #expect(model.rankedKeywords(in: text).map(\.key) == ["lake", "coast", "side", "reverse"])
        #expect(model.scores(for: text, topics: topics) == ["mixed": 1, "negative": -1])
        #expect(requests.requests == [["coast","coast"], ["lake coast reverse side","lake","coast","reverse","side"],
                                      ["lake coast reverse side","reverse","coast","reverse"]])
    }

    @Test func missingAssets() {
        #expect(TopicScoring.local(executable: nil, model: nil).state == .unavailable("off"))
        let absent = TopicScoring.local(executable: "/missing/llama-embedding", model: nil)
        #expect(absent.isConfigured)
        #expect(absent.state == .unavailable("not available"))
    }

    @Test func boundedAndSilentEncoders() {
        let input = Data(repeating: 65, count: 160_000)
        let echo = EmbeddingProcess.run(executable: "/bin/cat", arguments: [], input: input,
                                        outputLimit: input.count, timeout: 3)
        #expect(echo?.stdout == input)
        #expect(echo?.status == 0)
        let overflow = EmbeddingProcess.run(executable: "/usr/bin/yes", arguments: [], input: Data(),
                                            outputLimit: 4096, timeout: 3)
        #expect(overflow == nil)
        let start = ContinuousClock.now
        let silent = EmbeddingProcess.run(executable: "/bin/sleep", arguments: ["5"], input: Data(),
                                          outputLimit: 1, timeout: 0.05)
        #expect(silent == nil && start.duration(to: .now) < .seconds(3))
        let earlyExit = EmbeddingProcess.run(executable: "/usr/bin/false", arguments: [], input: input,
                                             outputLimit: 1, timeout: 3)
        #expect(earlyExit?.status != 0)
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["CIABOT_TEST_TOPIC_MODEL"] != nil))
    func realEmbeddings() async throws {
        let env = ProcessInfo.processInfo.environment
        let model = TopicScoring.local(executable: env["CIABOT_TEST_TOPIC_EXECUTABLE"], model: env["CIABOT_TEST_TOPIC_MODEL"])
        let deadline = ContinuousClock.now + .seconds(30)
        while model.state == .unavailable("loading"), ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(50)) }
        try #require(model.state == .ready)
        let topics = [ScoringTopic(name: "pets", examples: ["cat", "domestic kitten"]), ScoringTopic(name: "space", examples: ["galaxy", "space rocket"])]
        let scores = try #require(model.scores(for: TopicText("my playful little kitten"), topics: topics))
        let pets = try #require(scores["pets"]), space = try #require(scores["space"])
        #expect(pets > space)
        #expect(model.rankedKeywords(in: TopicText("kitten")).map(\.key) == ["kitten"])
        let long = TopicText(String(repeating: "猫 ", count: 850))
        let longScores = try #require(model.scores(for: long, topics: topics))
        #expect(Set(longScores.keys) == ["pets", "space"])
    }
}
