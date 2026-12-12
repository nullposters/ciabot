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

    @Test func defaultEnabledAndExplicitOptOut() {
        let absent = TopicScoring.local(environment: [:])
        #expect(absent.isConfigured)
        #expect(absent.state == .unavailable("not available"))
        #expect(absent.scores(for: TopicText("two words"), topics: [.init(name: "x", examples: ["test"])]) == nil)
        let off = TopicScoring.local(environment: ["CIABOT_TOPIC_MODEL": " Off ", "CIABOT_TOPIC_EXECUTABLE": "/bin/cat"])
        #expect(!off.isConfigured)
        #expect(off.state == .unavailable("off"))
    }

    @Test func localAssetDiscovery() throws {
        let files = FileManager.default
        let home = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? files.removeItem(at: home) }
        let data = home.appendingPathComponent(".local/share/ciabot")
        let executable = data.appendingPathComponent("bin/llama-embedding")
        let weights = data.appendingPathComponent("models/all-MiniLM-L6-v2-ggml-model-f16.gguf")
        let pathTool = home.appendingPathComponent("tools/llama-embedding")
        for url in [executable, weights, pathTool] {
            try files.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        }
        var env = ["HOME": home.path, "PATH": ":.:tools:\(pathTool.deletingLastPathComponent().path)"]
        #expect(TopicAssets(environment: env) == .missingExecutable)
        try files.createSymbolicLink(atPath: pathTool.path, withDestinationPath: "/bin/cat")
        #expect(TopicAssets(environment: env) == .missingModel)
        try Data().write(to: weights)
        #expect(TopicAssets(environment: env) == .installed(executable: pathTool.path, model: weights.path))
        try files.createSymbolicLink(atPath: executable.path, withDestinationPath: "/bin/cat")
        let installed = TopicAssets.installed(executable: executable.path, model: weights.path)
        #expect(TopicAssets(environment: env) == installed)
        #expect(TopicAssets(environment: ["XDG_DATA_HOME": data.deletingLastPathComponent().path]) == installed)

        env["CIABOT_TOPIC_EXECUTABLE"] = "/bin/cat"
        #expect(TopicAssets(environment: env) == .installed(executable: "/bin/cat", model: weights.path))
        env["CIABOT_TOPIC_EXECUTABLE"] = "llama-embedding"
        #expect(TopicAssets(environment: env) == .missingExecutable)
        env["CIABOT_TOPIC_EXECUTABLE"] = " "
        env["CIABOT_TOPIC_MODEL"] = home.appendingPathComponent("absent.gguf").path
        #expect(TopicAssets(environment: env) == .missingModel)
        let custom = home.appendingPathComponent("override.gguf")
        try Data().write(to: custom)
        env["CIABOT_TOPIC_MODEL"] = custom.path
        #expect(TopicAssets(environment: env) == .installed(executable: executable.path, model: custom.path))
        env["CIABOT_TOPIC_MODEL"] = "off"
        #expect(TopicAssets(environment: env) == .off)
    }

    @Test func failedProbeFallsBack() async throws {
        let model = TopicScoring.local(environment: ["CIABOT_TOPIC_EXECUTABLE": "/bin/cat", "CIABOT_TOPIC_MODEL": "/bin/cat"])
        let deadline = ContinuousClock.now + .seconds(5)
        while model.state == .unavailable("loading"), ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(model.isConfigured)
        #expect(model.state == .unavailable("not available"))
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

    @Test(.enabled(if: ProcessInfo.processInfo.environment["CIABOT_TEST_TOPICS"] == "1"
                   || ProcessInfo.processInfo.environment["CIABOT_TEST_TOPIC_MODEL"] != nil))
    func realEmbeddings() async throws {
        var env = ProcessInfo.processInfo.environment
        env["CIABOT_TOPIC_EXECUTABLE"] = env["CIABOT_TEST_TOPIC_EXECUTABLE"]
        env["CIABOT_TOPIC_MODEL"] = env["CIABOT_TEST_TOPIC_MODEL"]
        let model = TopicScoring.local(environment: env)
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
