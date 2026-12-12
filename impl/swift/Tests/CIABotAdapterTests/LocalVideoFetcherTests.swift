import CIABotCore
import Foundation
import Testing

@testable import CIABot

@Test("LocalVideoFetcher selects the first video after a photo and bounds the MP4")
private func localVideoFetcherCarousel() async throws {
    let url = "https://example.test/reel/1"
    let video = Data("0123ftypmp42".utf8)
    let fetcher = LocalVideoFetcher { arguments, _, _ in
        #expect(arguments.suffix(2) == ["--", url])
        if arguments.contains("-J") {
            return Data(#"{"entries":[{"formats":[{"protocol":"https","format_id":"image","ext":"jpg"}]},{"formats":[{"protocol":"https","format_id":"first","ext":"mp4"}]},{"formats":[{"protocol":"https","format_id":"last","ext":"mp4"}]}]}"#.utf8)
        }
        #expect(arguments.contains("first") && !arguments.contains("last"))
        #expect(arguments.contains("2") && arguments.contains("--no-cache-dir"))
        return video
    }
    #expect(try await fetcher.fetch(url, limit: video.count).bytes == video)
    await #expect(throws: LocalVideoFetcher.Failure.tooLarge) { try await fetcher.fetch(url, limit: video.count - 1) }
    let photos = LocalVideoFetcher { _, _, _ in Data(#"{"entries":[{"formats":[]}]}"#.utf8) }
    await #expect(throws: LocalVideoFetcher.Failure.noVideo) { try await photos.fetch(url, limit: 1024) }
    await #expect(throws: LocalVideoFetcher.Failure.unavailable) {
        try await LocalVideoFetcher(executable: "off").fetch(url, limit: 1024)
    }
    #expect((0...3).map(Video.limit) == [20, 20, 50, 100].map { $0 << 20 })
}

@Test("An unsupported first carousel video never selects a different post")
private func localVideoFetcherFirstVideo() async throws {
    let fetcher = LocalVideoFetcher { arguments, _, _ in
        #expect(arguments.contains("-J"))
        return Data(#"{"entries":[{"formats":[{"protocol":"m3u8_native","format_id":"hls","ext":"mp4","vcodec":"h264"}]},{"formats":[{"protocol":"https","format_id":"later","ext":"mp4"}]}]}"#.utf8)
    }
    await #expect(throws: LocalVideoFetcher.Failure.noVideo) {
        try await fetcher.fetch("https://example.test/reel/1", limit: 1024)
    }
}

@Test("LocalVideoFetcher limits actual process output, cancellation, timeout and unsuccessful exit")
private func localVideoFetcherProcess() async throws {
    func run(_ command: String, _ args: [String], _ seconds: Double = 1) async throws -> Data {
        try await LocalVideoFetcher.output(command, arguments: args, limit: 4, deadline: .now.advanced(by: .seconds(seconds)))
    }
    #expect(try await run("/bin/echo", ["ABC"]) == Data("ABC\n".utf8))
    await #expect(throws: LocalVideoFetcher.Failure.tooLarge) { try await run("/bin/echo", ["ABCD"]) }
    await #expect(throws: LocalVideoFetcher.Failure.failed) { try await run("/usr/bin/false", []) }
    await #expect(throws: LocalVideoFetcher.Failure.timeout) { try await run("/bin/sleep", ["5"], 0.05) }
    let sleeping = Task { try await run("/bin/sleep", ["5"]) }
    try await Task.sleep(for: .milliseconds(50))
    sleeping.cancel()
    await #expect(throws: CancellationError.self) { try await sleeping.value }
}

@Test("Downloader cleanup receives TERM and has bounded time to exit")
private func localVideoFetcherShutdown() async throws {
    let marker = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: marker) }
    // Print past the size cap only after the signal handler is in place.
    let handlesTerm = #"trap 'printf clean > "$1"; exit 0' TERM; printf 12345; while :; do :; done"#
    await #expect(throws: LocalVideoFetcher.Failure.tooLarge) {
        try await LocalVideoFetcher.output("/bin/sh", arguments: ["-c", handlesTerm, "launcher", marker.path],
                                           limit: 4, deadline: .now + .seconds(2))
    }
    #expect(FileManager.default.contents(atPath: marker.path) == Data("clean".utf8),
            "The launcher must receive SIGTERM and finish cleanup before SIGKILL")

    let start = ContinuousClock.now
    await #expect(throws: LocalVideoFetcher.Failure.tooLarge) {
        try await LocalVideoFetcher.output("/bin/sh", arguments: ["-c", "trap '' TERM; printf 12345; exec /bin/sleep 10"],
                                           limit: 4, deadline: .now + .seconds(2), stopGrace: .milliseconds(100))
    }
    let elapsed = start.duration(to: .now)
    #expect(elapsed >= .milliseconds(100) && elapsed < .seconds(5))
}

@Test("Video replies carry one attachment, a survivor reference, no text and no pings")
private func videoReplyPayload() async throws {
    let client = RecordingDiscordClient([.init()])
    let effects = DiscordMessageEffects(client: client)
    try await effects.upload(channelID: 1, messageID: 42, video: Video(bytes: Data([1, 2, 3])))
    let calls = await client.calls
    let call = try #require(calls.first)
    #expect(call.files.map(\.filename) == ["video.mp4"])
    let body = try call.json(as: [String: Any].self)
    #expect(body["content"] == nil)
    #expect((body["allowed_mentions"] as? [String: Any])?["parse"] as? [String] == [])
    #expect((body["message_reference"] as? [String: Any])?["message_id"] as? String == "42")
}
