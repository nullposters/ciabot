import Foundation
import Testing

@testable import CIABotCore

private enum Effect: Equatable {
    case upload(UInt64, Data)
    case replay(String)
    case reply(UInt64, String)
    case suppress(UInt64, UInt64)
    case sticker(UInt64, UInt64)
    case react(UInt64, String)
}

private actor DeliveryRecorder: MessageEffects {
    enum Failure: Error { case rejected }
    private(set) var events: [Effect] = []
    private var replayResults: [ReplayOutcome]
    private let failures: [Effect]
    private let afterPost: @Sendable () -> Void

    init(_ results: [ReplayOutcome] = [], failing: [Effect] = [], afterPost: @escaping @Sendable () -> Void = {}) {
        replayResults = results
        failures = failing
        self.afterPost = afterPost
    }

    func deliver(_ message: GatewayMessage, body: String) -> ReplayOutcome {
        events.append(.replay(body))
        afterPost()
        guard !replayResults.isEmpty else {
            Issue.record("Unexpected extra replay for message \(message.messageID)")
            return .original(messageID: message.messageID, reason: .postFailed)
        }
        return replayResults.removeFirst()
    }

    private func record(_ event: Effect, channelID: UInt64) throws {
        #expect(channelID == 2)
        events.append(event)
        if failures.contains(event) { throw Failure.rejected }
    }

    func reply(channelID: UInt64, messageID: UInt64, content: String) throws {
        try record(.reply(messageID, content), channelID: channelID)
    }

    func upload(channelID: UInt64, messageID: UInt64, video: Video) throws {
        try record(.upload(messageID, video.bytes), channelID: channelID)
    }

    func suppress(channelID: UInt64, messageID: UInt64, flags: UInt64) throws {
        try record(.suppress(messageID, flags), channelID: channelID)
    }

    func sticker(channelID: UInt64, messageID: UInt64, stickerID: UInt64) throws {
        try record(.sticker(messageID, stickerID), channelID: channelID)
    }

    func react(channelID: UInt64, messageID: UInt64, emoji: String) throws {
        try record(.react(messageID, emoji), channelID: channelID)
    }
}

private let permissions = MessagePermissions(
    viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true,
    sendMessagesInThreads: true, embedLinks: true, addReactions: true
)
private let link = "https://x.com/a?t=z"
private let fixedLink = "https://fxtwitter.com/a"
private let pipelineTime = Date(timeIntervalSince1970: 12345)

private func message(
    _ text: String = "hello " + link, parentID: UInt64? = nil, canReplace: Bool = true,
    permissions: MessagePermissions = permissions, isCurrent: @escaping @Sendable () -> Bool = { true },
    replayIsPresent: @escaping @Sendable (UInt64) -> Bool = { _ in true }
) -> GatewayMessage {
    GatewayMessage(
        guildID: 1, channelID: 2, messageID: 3, authorID: 4, content: text,
        timestamp: pipelineTime, flags: 16, parentID: parentID, permissions: permissions, canReplace: canReplace,
        replayIsPresent: replayIsPresent, isCurrent: isCurrent
    )
}

private func runPipeline(
    _ message: GatewayMessage, recorder: DeliveryRecorder, draw: @escaping @Sendable (Int) -> Int = { _ in 0 },
    edit: (inout GuildSettings) throws -> Void = { _ in },
    verify: (GuildStore) async throws -> Void = { _ in }
) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        var settings = try await store.observe(1)
        settings.baseChance = 100
        settings.maxChance = 100
        settings.words = [MatchTerm(text: "hello")]
        settings.styles = ["X"]
        settings.trackingSticker = 9
        try edit(&settings)
        let tally = try TallyDefinition(name: "greeting", words: settings.words, reaction: "🇧🇦🇩")
        try await store.createTally(tally, for: 1)
        let pipeline = MessagePipeline(store: store, effects: recorder, replay: { await recorder.deliver($0, body: $1) },
                                       diagnostic: { _ in }, draw: draw, fakeQuery: { _ in "?t=b" })
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: pipelineTime))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        try await verify(store)
    }
}

@Test("A match in flight survives a reorder but never credits a recreated tally")
private func tallyRecreatedDuringInference() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        var settings = try await store.observe(1)
        settings.randomChance = 0
        let kept = try TallyDefinition(name: "kept", words: [], reaction: "🐈", topic: ["cats"])
        let replaced = try TallyDefinition(name: "replaced", words: [], reaction: "🐾", topic: ["cats"])
        try await store.createTally(kept, for: 1)
        try await store.createTally(replaced, for: 1)
        let requests = TopicRequests(), resume = DispatchSemaphore(value: 0)
        let model = TopicScoring(state: { .ready }, similarities: { text, examples in
            requests.append([text])
            if resume.wait(timeout: .now() + 10) == .timedOut { Issue.record("Tally edit stalled during inference") }
            return examples.map { _ in 1 }
        })
        let recorder = DeliveryRecorder()
        let pipeline = MessagePipeline(store: store, effects: recorder, replay: { await recorder.deliver($0, body: $1) },
                                       diagnostic: { Issue.record("\($0)") }, topicModel: model)
        let event = message("fluffy kitten")
        let eligibility = try #require(MessageEligibility.evaluate(event, settings: settings, now: pipelineTime))
        let pending = Task.detached { [settings] in
            await pipeline.handle(event, settings: settings, eligibility: eligibility)
        }
        defer { resume.signal() }
        let deadline = ContinuousClock.now + .seconds(5)
        while requests.requests.isEmpty, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(2)) }
        try #require(!requests.requests.isEmpty)
        try await database.withStore { moderator in
            try await moderator.deleteTally("replaced", for: 1)
            // Even the same definition and a reused SQLite rowid represent a fresh tally.
            try await moderator.createTally(replaced, for: 1)
            try await moderator.editConfiguration(for: 1, apply: true) { _, tallies in
                tallies = try TallyDefinitions(tallies.all.reversed())
            }
        }
        resume.signal()
        await pending.value
        #expect(try await store.leaderboard("replaced", for: 1).entries.isEmpty)
        #expect(try await store.leaderboard("kept", for: 1).entries.map(\.count) == [1])
        #expect(await recorder.events == [.react(3, "🐈")])
    }
}

@Test("Fake tracking queries leave the pipeline's redaction draws intact in both embed modes",
      arguments: [EmbedsMode.reply, .replace])
private func pipelineDrawOrder(mode: EmbedsMode) async throws {
    let recorder = DeliveryRecorder([.replaced(messageID: 77)])
    await confirmation("Two redaction rolls, two styles and one sticker draw", expectedCount: 5) { roll in
        do {
            try await runPipeline(message("hello " + link + " hello"), recorder: recorder, draw: { bound in
                roll()
                #expect(bound == 100 || bound == 2)
                return bound == 2 ? 1 : 0
            }, edit: {
                $0.styles = ["A", "B"]
                $0.embedsMode = mode
                $0.trackingMode = .fake
            })
        } catch { Issue.record(error) }
    }
    let events = await recorder.events
    let disguised = fixedLink + "?t=b"
    #expect(events.first == .replay("`B` " + (mode == .replace ? disguised : link) + " `B`"))
    #expect(events.contains(.reply(77, disguised)) == (mode == .reply))
}

@Test("The combined replay credits the original message, sends the tracking sticker once, and orders reactions")
private func combinedEffects() async throws {
    let recorder = DeliveryRecorder([.replaced(messageID: 77)], failing: [.react(77, "🇦")])
    try await runPipeline(message(), recorder: recorder, edit: { settings in
        settings.reactions = [try UserReactionRule(userID: 4, reaction: "🌵", chance: 100)]
    }, verify: { store in
        let entries = try await store.leaderboard("greeting", for: 1).entries
        #expect(entries.map(\.userID) == [4])
        #expect(entries.map(\.count) == [1])
    })
    #expect(await recorder.events == [
        .replay("`X` " + fixedLink), .sticker(77, 9), .react(77, "🇧"), .react(77, "🇦"), .react(77, "🌵"),
    ])
}

@Test("A rejected combined post retries censorship alone and suppresses previews after the fixed-link reply", arguments: [false, true])
private func retryCensored(inThread: Bool) async throws {
    let recorder = DeliveryRecorder([.original(messageID: 3, reason: .postFailed), .replaced(messageID: 77)])
    try await runPipeline(message(parentID: inThread ? 20 : nil), recorder: recorder)
    #expect(await recorder.events == [
        .replay("`X` " + fixedLink), .replay("`X` " + link), .reply(77, fixedLink), .suppress(77, 0),
        .sticker(77, 9), .react(77, "🇧"), .react(77, "🇦"), .react(77, "🇩"),
    ])
}

@Test("An oversized fixed body still allows a censored replay within the limit")
private func oversizedReplacement() async throws {
    let prefix = String(repeating: "a", count: 1973) + " "
    let recorder = DeliveryRecorder([.replaced(messageID: 77)])
    try await runPipeline(message(prefix + "hello " + link), recorder: recorder)
    let events = await recorder.events
    #expect(events.first == .replay(prefix + "`X` " + link))
    #expect(events.contains(.reply(77, fixedLink)))
    #expect(events.contains(.sticker(77, 9)))
}

@Test("After rollback or missing replay permissions the embed reply targets the original")
private func replayFallback() async throws {
    for reason in [ReplayFailure.rolledBack, .missingPermissions] {
        let recorder = DeliveryRecorder([.original(messageID: 3, reason: reason)])
        try await runPipeline(message(), recorder: recorder)
        #expect(await recorder.events == [
            .replay("`X` " + fixedLink), .reply(3, fixedLink), .suppress(3, 16), .sticker(3, 9),
            .react(3, "🇧"), .react(3, "🇦"), .react(3, "🇩"),
        ])
    }
}

@Test("Oversized fixer-host expansions split at link boundaries and only complete deliveries suppress previews",
      arguments: [false, true])
private func splitFixedReplies(failFirst: Bool) async throws {
    let host = "https://fxtwitter.com/"
    let first = String(repeating: "a", count: 1000 - host.count)
    let second = String(repeating: "b", count: 999 - host.count)
    let original = [first, second, "c"].map { "https://x.com/" + $0 }.joined(separator: " ")
    #expect(original.count <= ReplayText.maxLength)
    let batch = Effect.reply(3, host + first + "\n" + host + second)
    let recorder = DeliveryRecorder(failing: failFirst ? [batch] : [])
    try await runPipeline(message(original), recorder: recorder)
    let replies = [batch, .reply(3, host + "c")]
    #expect(await recorder.events == (failFirst ? replies : replies + [.suppress(3, 16)]))
}

@Test("An unavailable short-link upload never echoes an unchanged link or hides an uncovered preview")
private func shortLinkFallback() async throws {
    let clean = "https://fb.watch/AbC/"
    let tracked = clean + "?fbclid=token"
    let noChange = DeliveryRecorder()
    try await runPipeline(message(clean), recorder: noChange, edit: { $0.embedsMode = .reply })
    #expect(await noChange.events.isEmpty)
    let repeated = DeliveryRecorder()
    try await runPipeline(message(clean + " " + tracked), recorder: repeated, edit: { $0.embedsMode = .reply })
    #expect(await repeated.events == [.reply(3, clean), .suppress(3, 16), .sticker(3, 9)])
    let mixed = DeliveryRecorder()
    try await runPipeline(message(clean + " https://example.org/?fbclid=a"), recorder: mixed,
                          edit: { $0.embedsMode = .reply })
    #expect(await mixed.events == [.reply(3, "https://example.org/"), .sticker(3, 9)])
}

@Test("One oversized fixed link does not hide previews or prevent delivering other links")
private func oversizedSingleLink() async throws {
    let original = "https://x.com/" + String(repeating: "a", count: 1967) + " https://x.com/c"
    #expect(original.count <= ReplayText.maxLength)
    let recorder = DeliveryRecorder()
    try await runPipeline(message(original), recorder: recorder, edit: {
        $0.embedFixes = [try EmbedRule(site: "x.com", host: "expanded-fixer.example.com")]
    })
    #expect(await recorder.events == [.reply(3, "https://expanded-fixer.example.com/c")])
}

private struct StickerVideo: VideoFetcher {
    func fetch(_ url: String, limit: Int) async throws -> Video { Video(bytes: Data([1])) }
}

@Test("A delayed sticker checks the closest success even when a later one supersedes it",
      arguments: [[], [-2], [2], [5]])
private func deferredStickerCooldown(neighbors: [Int]) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        var settings = try await store.observe(1)
        settings.embedsMode = .reply
        settings.enabled = false
        settings.talliesEnabled = false
        settings.trackingSticker = 9
        settings.trackingStickerCooldown = 5
        let recorder = DeliveryRecorder()
        let pipeline = MessagePipeline(store: store, effects: recorder, replay: { await recorder.deliver($0, body: $1) },
                                       diagnostic: { Issue.record("\($0)") }, fetcher: StickerVideo(), draw: { _ in 0 })
        let (jobs, input) = AsyncStream<VideoDelivery.Job>.makeStream()
        for offset in (neighbors + [0, 10]).sorted() {
            let message = GatewayMessage(
                guildID: 1, channelID: 2, messageID: UInt64(100 + offset), authorID: 4,
                content: "https://instagram.com/p/1?igsh=a",
                videoDelivery: offset == 0 ? .deferred { input.yield($0) } : .inline,
                timestamp: pipelineTime.addingTimeInterval(Double(offset)),
                permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, attachFiles: true)
            )
            let eligible = try #require(MessageEligibility.evaluate(message, settings: settings, now: message.timestamp))
            await pipeline.handle(message, settings: settings, eligibility: eligible)
        }
        input.finish()
        var iterator = jobs.makeAsyncIterator()
        let job = try #require(await iterator.next())
        await job()
        let events = await recorder.events
        #expect(events.contains(.sticker(110, 9)))
        #expect(events.contains(.sticker(100, 9)) == (neighbors.isEmpty || neighbors == [5]))
    }
}

@Test("In-flight stickers block only nearby messages and failed sends do not advance the cooldown")
private func concurrentStickerCooldown() async throws {
    func post(_ time: UInt64) -> GatewayMessage {
        GatewayMessage(guildID: 1, channelID: 2, messageID: time, authorID: 4, content: link,
                       timestamp: pipelineTime.addingTimeInterval(Double(time)))
    }
    let history = StickerHistory()
    #expect(await history.reserve(post(10), cooldown: 5))
    #expect(await history.reserve(post(5), cooldown: 5))
    #expect(await !history.reserve(post(11), cooldown: 5))
    await history.complete(post(10), sent: true)
    await history.complete(post(5), sent: false)
    #expect(await history.reserve(post(4), cooldown: 5))
    #expect(await !history.reserve(post(14), cooldown: 5))
}

@Test("An unconfirmed survivor stops delivery after recording the tally")
private func terminalReplayFailure() async throws {
    let outcomes: [ReplayOutcome] = [
        .cleanupFailed(originalID: 3, replayID: 77), .unconfirmedPost(originalID: 3),
        .unconfirmedDelete(originalID: 3, replayID: 77), .sourceChanged(originalID: 3),
    ]
    for outcome in outcomes {
        let recorder = DeliveryRecorder([outcome])
        try await runPipeline(message(), recorder: recorder, edit: { settings in
            settings.reactions = [try UserReactionRule(userID: 4, reaction: "🌵", chance: 100)]
        }, verify: { store in
            let board = try await store.leaderboard("greeting", for: 1)
            #expect(board.entries.first?.count == 1)
        })
        #expect(await recorder.events == [.replay("`X` " + fixedLink)])
    }
}

private final class OriginalVersion: @unchecked Sendable {
    private let lock = NSLock()
    private var current = true
    func changed() { lock.withLock { current = false } }
    func isCurrent() -> Bool { lock.withLock { current } }
}

@Test("A pending edit counts the original text once and skips Discord effects")
private func sourceValidity() async throws {
    let skipped = DeliveryRecorder()
    try await runPipeline(message(isCurrent: { false }), recorder: skipped, verify: { store in
        let board = try await store.leaderboard("greeting", for: 1)
        #expect(board.entries.map(\.userID) == [4])
        #expect(board.entries.map(\.count) == [1])
    })
    #expect(await skipped.events.isEmpty)
}

@Test("Deleting the original preserves effects on a confirmed replay")
private func confirmedReplayEffects() async throws {
    let original = OriginalVersion()
    let replaced = DeliveryRecorder([.replaced(messageID: 77)], afterPost: { original.changed() })
    try await runPipeline(message(isCurrent: { original.isCurrent() }), recorder: replaced)
    #expect(await replaced.events == [.replay("`X` " + fixedLink), .sticker(77, 9),
                                      .react(77, "🇧"), .react(77, "🇦"), .react(77, "🇩")])
}

@Test("A deleted replacement receives no follow-up sticker or reactions")
private func deletedReplayEffects() async throws {
    let recorder = DeliveryRecorder([.replaced(messageID: 77)])
    try await runPipeline(message(replayIsPresent: { $0 != 77 }), recorder: recorder)
    #expect(await recorder.events == [.replay("`X` " + fixedLink)])
}

@Test("Thread send permission controls replies on messages with attachments")
private func threadReplyPermission() async throws {
    var channelOnly = permissions
    channelOnly.sendMessagesInThreads = false
    let denied = DeliveryRecorder()
    try await runPipeline(message(parentID: 20, canReplace: false, permissions: channelOnly), recorder: denied)
    #expect(await denied.events == [.react(3, "🇧"), .react(3, "🇦"), .react(3, "🇩")])

    var threadOnly = permissions
    threadOnly.sendMessages = false
    let allowed = DeliveryRecorder()
    try await runPipeline(message(parentID: 20, canReplace: false, permissions: threadOnly), recorder: allowed)
    #expect(await allowed.events == [.reply(3, fixedLink), .suppress(3, 16), .sticker(3, 9),
                                     .react(3, "🇧"), .react(3, "🇦"), .react(3, "🇩")])
}

@Test("A failed reply skips suppression and sticker, while failed suppression keeps the delivered fix")
private func failedReplyEffects() async throws {
    let failed = DeliveryRecorder(failing: [.reply(3, fixedLink)])
    try await runPipeline(message(canReplace: false), recorder: failed)
    #expect(await failed.events == [.reply(3, fixedLink), .react(3, "🇧"), .react(3, "🇦"), .react(3, "🇩")])
    let delivered = DeliveryRecorder(failing: [.suppress(3, 16)])
    try await runPipeline(message(canReplace: false), recorder: delivered)
    #expect(await delivered.events.contains(.sticker(3, 9)))
}
