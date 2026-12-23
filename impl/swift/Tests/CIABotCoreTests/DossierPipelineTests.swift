import Foundation
import Testing

@testable import CIABotCore

private let messageTime = Date(timeIntervalSince1970: 20_000 * 86_400 + 3 * 3600)
private let dossierPermissions = MessagePermissions(viewChannel: true, manageMessages: true, manageWebhooks: true,
                                                    sendMessages: true, sendMessagesInThreads: true, embedLinks: true,
                                                    addReactions: true)

private func original(_ text: String, id: UInt64 = 1, roles: Set<UInt64>? = [], parent: UInt64? = nil,
                      canReplace: Bool = true, reply: ReplayText.Reply.Author? = nil,
                      videoDelivery: VideoDelivery = .inline, permissions: MessagePermissions = dossierPermissions,
                      current: @escaping @Sendable () -> Bool = { true }) -> GatewayMessage {
    GatewayMessage(guildID: 7, channelID: 22, messageID: id, authorID: 33, content: text, authorRoles: roles,
                   videoDelivery: videoDelivery, timestamp: messageTime, isReply: reply != nil, parentID: parent,
                   permissions: permissions, canReplace: canReplace,
                   reply: reply.map { .init(guildID: "7", channelID: "22", messageID: "100", author: $0) },
                   isCurrent: current)
}

private final class DossierEffects: MessageEffects, @unchecked Sendable {
    enum Event: Equatable { case replay(String), reply, sticker, suppress, upload, react(UInt64, String), diagnostic(String) }
    private let lock = NSLock()
    private var recorded: [Event] = []
    private let afterReaction: @Sendable (String) async throws -> Void

    init(afterReaction: @escaping @Sendable (String) async throws -> Void = { _ in }) {
        self.afterReaction = afterReaction
    }

    var events: [Event] { lock.withLock { recorded } }
    func record(_ event: Event) { lock.withLock { recorded.append(event) } }
    func upload(channelID: UInt64, messageID: UInt64, video: Video) async throws { record(.upload) }
    func reply(channelID: UInt64, messageID: UInt64, content: String) async throws { record(.reply) }
    func suppress(channelID: UInt64, messageID: UInt64, flags: UInt64) async throws { record(.suppress) }
    func sticker(channelID: UInt64, messageID: UInt64, stickerID: UInt64) async throws { record(.sticker) }
    func react(channelID: UInt64, messageID: UInt64, emoji: String) async throws {
        record(.react(messageID, emoji))
        try await afterReaction(emoji)
    }
}

private func pipeline(_ store: GuildStore, _ effects: DossierEffects, model: TopicScoring = .off,
                      outcome: ReplayOutcome = .replaced(messageID: 44),
                      fetcher: (any VideoFetcher)? = nil,
                      draw: @escaping @Sendable (Int) -> Int = { _ in 0 }) -> MessagePipeline {
    .init(store: store, effects: effects, replay: { _, body in effects.record(.replay(body)); return outcome },
          diagnostic: { effects.record(.diagnostic($0)) }, fetcher: fetcher, topicModel: model, draw: draw, fakeQuery: { $0 })
}

private func process(_ message: GatewayMessage, store: GuildStore, pipeline: MessagePipeline) async throws {
    let settings = try await store.settings(for: 7)
    if let gates = MessageEligibility.evaluate(message, settings: settings, now: messageTime) {
        await pipeline.handle(message, settings: settings, eligibility: gates)
    }
}

private func withDossier(_ body: (GuildStore, TemporaryGuildDatabase) async throws -> Void) async throws {
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    try await db.withStore { store in
        _ = try await store.observe(7)
        try await store.updateSettings(for: 7) {
            $0.dossiersEnabled = true
            $0.randomChance = 0
            $0.reactions = []
        }
        try #require(try await store.enlist(for: 7, user: 33, at: messageTime, eligible: { _ in true }))
        try await body(store, db)
    }
}

private func day(_ store: GuildStore) async throws -> DossierTotals? {
    try await store.dossier(for: 7, user: 33, now: messageTime)?.days[20_000]
}

private func configureReactions(_ store: GuildStore) async throws {
    try await store.updateSettings(for: 7) {
        $0.embedsMode = .reply
        $0.dossierReactions = [.init(interest: "pets", reaction: "🐈")]
        $0.reactions = [try UserReactionRule(userID: 33, reaction: "🌿", chance: 100)]
    }
    try await store.createTally(TallyDefinition(name: "cats", words: [.init(text: "kitten")], reaction: "🐾"), for: 7)
}

private func importPetsReaction(_ reaction: String?, store: GuildStore) async throws {
    let rows = reaction.map { "[{interest = \"pets\", reaction = \"\($0)\"}]" } ?? "[]"
    let file = try SettingsImport(Data("format = 1\ndossier_reactions = \(rows)\n".utf8))
    _ = try await file.process(store: store, guild: 7, inventory: .init(channels: [], roles: [], stickers: []), apply: true)
}

private let petsModel = TopicScoring(state: { .ready }, similarities: { _, examples in
    examples.map { $0 == "cats" ? 1 : 0 }
})

private struct DossierTestVideo: VideoFetcher {
    func fetch(_ url: String, limit: Int) async throws -> Video { Video(bytes: Data([1])) }
}

@Suite private struct DossierPipelineTests {
    @Test func queuedBeforeEnlistment() async throws {
        try await withDossier { store, _ in
            _ = try await store.forget(for: 7, user: 33)
            _ = try await store.enlist(for: 7, user: 33, at: messageTime.addingTimeInterval(1)) { _ in true }
            let model = TopicScoring(state: { .ready }, similarities: { _, _ in
                Issue.record("Dossier scoring must not include an earlier queued message")
                return nil
            })
            try await process(original("kitten plays"), store: store, pipeline: pipeline(store, DossierEffects(), model: model))
            #expect(try await day(store) == nil)
        }
    }

    @Test func originalThreadRepliesAndReadiness() async throws {
        try await withDossier { store, _ in
            try await store.updateSettings(for: 7) {
                $0.enabled = false; $0.talliesEnabled = false; $0.reactionsEnabled = false; $0.pausedForever = true
                $0.channelMode = .deny; $0.channels = [9]; $0.channelsCover = .redaction
            }
            let log = TopicRequests(.unavailable("loading"))
            let model = TopicScoring(state: { log.state }, similarities: { text, examples in
                log.append([text] + examples)
                return examples.map { text == "kitten plays" && $0 == "cats" ? 0.6 : 0.1 }
            })
            let effects = DossierEffects(), engine = pipeline(store, effects, model: model, draw: { _ in Issue.record("Unexpected draw"); return 0 })
            try await process(original("kitten plays", parent: 9, reply: .unknown), store: store, pipeline: engine)
            log.set(.ready)
            try await process(original("kitten", id: 2, parent: 9, reply: .user(id: "33")), store: store, pipeline: engine)
            try await process(original("no interest", id: 3, parent: 9, canReplace: false, reply: .webhook), store: store, pipeline: engine)
            try await process(original("kitten <@123> plays", id: 4, parent: 9, reply: .user(id: "60"), current: { false }),
                              store: store, pipeline: engine)
            let totals = try #require(try await day(store))
            #expect(totals.messages == 4 && totals.hours[3] == 4 && totals.scored == 2 && totals.redactions == 0)
            #expect(totals.channels == ["9": 4] && totals.replies == ["60": 1] && totals.interests == ["pets": 1])
            #expect(log.requests.map { $0.first } == ["no interest", "kitten plays"])
            #expect(effects.events.isEmpty)
        }
    }

    @Test func broadAndDossierGatesPrecedeScoring() async throws {
        try await withDossier { store, _ in
            let effects = DossierEffects()
            let model = TopicScoring(state: { .ready }, similarities: { _, _ in Issue.record("Unexpected inference"); return nil })
            let engine = pipeline(store, effects, model: model, draw: { _ in Issue.record("Unexpected draw"); return 0 })
            try await store.updateSettings(for: 7) {
                $0.channels = [90]; $0.channelMode = .deny; $0.channelsCover = .everything
                $0.exclusions = [.init(target: .role(4), features: [.dossiers])]
            }
            try await process(original("two words", roles: [4]), store: store, pipeline: engine)
            try await process(original("two words", roles: nil), store: store, pipeline: engine)
            try await process(original("two words", parent: 90, current: { false }), store: store, pipeline: engine)
            try await process(original(">>two words"), store: store, pipeline: engine)
            try await store.updateSettings(for: 7) { $0.exclusions = [.init(target: .user(33), features: [.dossiers])] }
            try await process(original("two words"), store: store, pipeline: engine)
            try await store.updateSettings(for: 7) { $0.dossiersEnabled = false; $0.exclusions = [] }
            try await process(original("two words"), store: store, pipeline: engine)
            #expect(try await day(store) == nil)
            _ = try await store.forget(for: 7, user: 33)
            try await store.updateSettings(for: 7) { $0.dossiersEnabled = true }
            try await process(original("two words"), store: store, pipeline: engine)
            #expect(try await day(store) == nil)
            #expect(effects.events.isEmpty)
        }
    }

    enum ReplayCase: CaseIterable {
        case random, keywordsAndLink, embedOnly, rolledBack, rejected, unconfirmed
    }

    @Test(arguments: ReplayCase.allCases)
    func replayOutcomes(_ scenario: ReplayCase) async throws {
        try await withDossier { store, _ in
            try await store.updateSettings(for: 7) {
                $0.randomChance = scenario == .embedOnly ? 0 : 10_000
                $0.randomWordChance = 0
                $0.randomMode = scenario == .keywordsAndLink ? .keywords : .words
                $0.styles = ["X"]
            }
            let outcome: ReplayOutcome = switch scenario {
            case .rolledBack: .original(messageID: 1, reason: .rolledBack)
            case .rejected: .original(messageID: 1, reason: .postFailed)
            case .unconfirmed: .cleanupFailed(originalID: 1, replayID: 44)
            default: .replaced(messageID: 44)
            }
            let effects = DossierEffects()
            let model = TopicScoring(state: { .ready }, similarities: { _, examples in examples.map { $0 == "kitten" ? 1 : 0 } })
            let engine = pipeline(store, effects, model: model, outcome: outcome)
            let combined = scenario == .keywordsAndLink || scenario == .embedOnly
            let content = "kitten plays js" + (combined ? " https://x.com/agent/status/123" : "")
            // The default js tally skips URLs. A tally without that flag exercises combined replay credit.
            try await store.createTally(TallyDefinition(name: "cats", words: [.init(text: "kitten")], reaction: "🐾"), for: 7)
            try await process(original(content), store: store, pipeline: engine)
            let totals = try #require(try await day(store))
            #expect(totals.messages == 1 && totals.scored == 1)
            let covered = scenario == .random || scenario == .keywordsAndLink
            #expect(totals.redactions == (covered ? 1 : 0))
            let replays = effects.events.compactMap { event -> String? in if case .replay(let body) = event { return body }; return nil }
            #expect(replays.count == 1)
            if scenario == .keywordsAndLink { #expect(replays == ["`X` plays js https://fxtwitter.com/agent/status/123"]) }
            let board = try await store.leaderboard("cats", for: 7)
            #expect(board.entries.first?.userID == 33 && board.entries.first?.count == 1)
            if scenario == .unconfirmed {
                #expect(!effects.events.contains(where: { if case .react = $0 { true } else { false } }))
            } else {
                let target: UInt64 = (covered || scenario == .embedOnly) ? 44 : 1
                #expect(effects.events.contains(.react(target, "🐾")))
            }
        }
    }

    enum InFlightChange: CaseIterable { case forget, reenlist, exclude, disable, restrictChannel }

    @Test func readinessChangesForSubsequentOriginalsAcrossFeatures() async throws {
        try await withDossier { store, _ in
            try await store.updateSettings(for: 7) {
                $0.randomMode = .keywords
                $0.randomChance = 10_000
                $0.randomWordChance = 0
                $0.styles = ["X"]
            }
            try await store.createTally(TallyDefinition(name: "cats", words: [.init(text: "paws")],
                                                       reaction: "🐾", topic: ["kitten"]), for: 7)
            let log = TopicRequests(.unavailable("loading"))
            let model = TopicScoring(state: { log.state }, similarities: { text, examples in
                log.append([text] + examples)
                return examples.map { ["kitten", "cats"].contains($0) ? 0.9 : 0.1 }
            })
            let effects = DossierEffects()
            let engine = pipeline(store, effects, model: model)
            try await process(original("fluffy kitten"), store: store, pipeline: engine)
            #expect(log.requests.isEmpty)
            let first = try #require(try await day(store))
            #expect(first.scored == 0 && first.redactions == 1)
            #expect(try await store.leaderboard("cats", for: 7).entries.isEmpty)

            log.set(.ready)
            try await process(original("fluffy kitten", id: 2), store: store, pipeline: engine)
            let both = try #require(try await day(store))
            #expect(both.messages == 2 && both.scored == 1 && both.redactions == 2 && both.interests == ["pets": 1])
            #expect(log.requests.count == 3)
            let board = try await store.leaderboard("cats", for: 7)
            #expect(board.entries.first?.userID == 33 && board.entries.first?.count == 1)
            #expect(effects.events == [.replay("`X` kitten"), .replay("fluffy `X`"), .react(44, "🐾")])
        }
    }

    @Test func editedDuringKeywordRankingRetainsOriginalActivity() async throws {
        try await withDossier { store, _ in
            try await store.updateSettings(for: 7) {
                $0.randomMode = .keywords
                $0.randomChance = 10_000
            }
            let version = TopicRequests()
            let requests = TopicRequests()
            let model = TopicScoring(state: { .ready }, similarities: { text, examples in
                requests.append([text])
                if examples == ["kitten", "plays"] { version.set(.unavailable("edited")) }
                return examples.map { $0 == "cats" ? 1 : 0 }
            })
            let effects = DossierEffects()
            let engine = pipeline(store, effects, model: model)
            try await process(original("kitten plays", current: { version.state == .ready }), store: store, pipeline: engine)
            #expect(requests.requests == [["kitten plays"], ["kitten plays"]])
            #expect(effects.events.isEmpty)
            let totals = try #require(try await day(store))
            #expect(totals.messages == 1 && totals.redactions == 0 && totals.scored == 1)
            #expect(totals.interests == ["pets": 1])
        }
    }

    @Test(arguments: InFlightChange.allCases)
    func consentChangesDuringInference(_ change: InFlightChange) async throws {
        try await withDossier { store, _ in
            let requests = TopicRequests(), release = DispatchSemaphore(value: 0)
            let model = TopicScoring(state: { .ready }, similarities: { text, examples in
                requests.append([text])
                if release.wait(timeout: .now() + 10) == .timedOut { Issue.record("Consent update stalled during inference") }
                return examples.map { _ in 1 }
            })
            let effects = DossierEffects(), engine = pipeline(store, effects, model: model)
            let pending = Task.detached { try await process(original("kitten plays"), store: store, pipeline: engine) }
            defer { release.signal() }
            let deadline = ContinuousClock.now + .seconds(5)
            while requests.requests.isEmpty, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(2)) }
            try #require(!requests.requests.isEmpty)
            switch change {
            case .forget, .reenlist:
                try #require(try await store.forget(for: 7, user: 33))
                if change == .reenlist {
                    try #require(try await store.enlist(for: 7, user: 33, at: messageTime, eligible: { _ in true }))
                }
            case .exclude:
                try await store.updateSettings(for: 7) { $0.exclusions = [.init(target: .user(33), features: [.dossiers])] }
            case .restrictChannel: try await store.updateSettings(for: 7) { $0.dossierChannels = [10] }
            case .disable: try await store.updateSettings(for: 7) { $0.dossiersEnabled = false }
            }
            release.signal()
            try await pending.value
            #expect(try await day(store) == nil)
            #expect(effects.events.isEmpty)
        }
    }

    @Test func threadUsesParentAtIntake() async throws {
        try await withDossier { store, _ in
            let message = original("two words", parent: 10)
            try await store.updateSettings(for: 7) { $0.dossierChannels = [22] }
            let intake = try await store.queueDossierIntake(guild: 7, user: 33, roles: [], timestamp: messageTime,
                                                           content: message.content).value
            try await store.updateSettings(for: 7) { $0.dossierChannels = [10] }
            let latest = try await store.settings(for: 7)
            var gates = try #require(MessageEligibility.evaluate(message, settings: latest, now: messageTime))
            #expect(gates.canRecord)
            gates.constrainRecording(to: intake, for: message)
            #expect(!gates.canRecord)
            let engine = pipeline(store, DossierEffects())
            await engine.handle(message, settings: latest, eligibility: gates)
            #expect(try await day(store) == nil)
            try await process(original("two words", id: 2, parent: 10), store: store, pipeline: engine)
            #expect(try await day(store)?.channels == ["10": 1])
        }
    }

    @Test func importedExamplesAndReactionOrder() async throws {
        try await withDossier { store, _ in
            let file = try SettingsImport(Data("""
                format = 1
                dossier_interests = ["Zelda"]
                dossier_examples = [{interest = "zelda", examples = ["hyrule"]}]
                dossier_reactions = [{interest = "zelda", reaction = "🗡️"}]
                reactions = [{user = 33, reaction = "🌿"}]
                tallies = [{name = "game", reaction = "🎮", words = {word = ["hyrule"]}}]
                random_chance = 10000
                random_word_chance = 0
                """.utf8))
            _ = try await file.process(store: store, guild: 7, inventory: .init(channels: [], roles: [], stickers: []), apply: true)
            let model = TopicScoring(state: { .ready }, similarities: { _, examples in examples.map { $0 == "hyrule" ? 1 : 0 } })
            let effects = DossierEffects(), engine = pipeline(store, effects, model: model)
            try await process(original("hyrule kingdom"), store: store, pipeline: engine)
            #expect(try await day(store)?.interests == ["Zelda": 1])
            #expect(effects.events.suffix(3) == [.react(44, "🎮"), .react(44, "🌿"), .react(44, "🗡️")])

            try await store.updateSettings(for: 7) {
                $0.reactionsEnabled = false
                $0.exclusions = [.init(target: .user(33), features: [.reactions])]
            }
            try await process(original("hyrule again", id: 2), store: store, pipeline: engine)
            #expect(effects.events.last == .react(44, "🗡️"))
        }
    }

    @Test(arguments: [nil, "🐕"] as [String?])
    func importedReactionChangesDuringScoring(_ replacement: String?) async throws {
        try await withDossier { store, _ in
            try await configureReactions(store)
            let requests = TopicRequests(), release = DispatchSemaphore(value: 0)
            let model = TopicScoring(state: { .ready }, similarities: { text, examples in
                requests.append([text])
                if release.wait(timeout: .now() + 10) == .timedOut { Issue.record("Reaction import stalled during inference") }
                return examples.map { $0 == "cats" ? 1 : 0 }
            })
            let effects = DossierEffects(), engine = pipeline(store, effects, model: model)
            let pending = Task.detached { try await process(original("kitten plays"), store: store, pipeline: engine) }
            defer { release.signal() }
            let deadline = ContinuousClock.now + .seconds(5)
            while requests.requests.isEmpty, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(2)) }
            try #require(!requests.requests.isEmpty)
            try await importPetsReaction(replacement, store: store)
            release.signal()
            try await pending.value

            #expect(try await day(store)?.interests == ["pets": 1])
            let expected: [DossierEffects.Event] = [.react(1, "🐾"), .react(1, "🌿")]
                + (replacement.map { [.react(1, $0)] } ?? [])
            #expect(effects.events == expected)
        }
    }

    enum DeferredReactionChange: CaseIterable { case unchanged, removed, replaced, reenlisted, excluded }

    @Test(arguments: DeferredReactionChange.allCases)
    func interestReactionIsRecheckedBeforeDeferredDelivery(_ change: DeferredReactionChange) async throws {
        try await withDossier { store, _ in
            try await configureReactions(store)
            let (jobs, input) = AsyncStream<VideoDelivery.Job>.makeStream()
            let effects = DossierEffects(), engine = pipeline(store, effects, model: petsModel, fetcher: DossierTestVideo())
            var permissions = dossierPermissions
            permissions.attachFiles = true
            let message = original("kitten plays https://instagram.com/p/1", videoDelivery: .deferred { input.yield($0) },
                                   permissions: permissions)
            try await process(message, store: store, pipeline: engine)
            input.finish()
            var iterator = jobs.makeAsyncIterator()
            let job = try #require(await iterator.next())
            #expect(effects.events.isEmpty)
            #expect(try await day(store)?.interests == ["pets": 1])

            switch change {
            case .unchanged: break
            case .removed: try await importPetsReaction(nil, store: store)
            case .replaced: try await importPetsReaction("🐕", store: store)
            case .reenlisted:
                try #require(try await store.forget(for: 7, user: 33))
                try #require(try await store.enlist(for: 7, user: 33, at: messageTime, eligible: { _ in true }))
            case .excluded:
                try await store.updateSettings(for: 7) { $0.exclusions = [.init(target: .user(33), features: [.dossiers])] }
            }
            await job()

            #expect(effects.events.contains(.upload))
            let reactions = effects.events.filter { if case .react = $0 { true } else { false } }
            let expected: [DossierEffects.Event] = [.react(1, "🐾"), .react(1, "🌿")]
                + (change == .unchanged ? [.react(1, "🐈")] : [])
            #expect(reactions == expected)
        }
    }

    @Test func reactionRemovedDuringOrdinaryDelivery() async throws {
        try await withDossier { store, _ in
            try await configureReactions(store)
            let effects = DossierEffects { emoji in
                if emoji == "🌿" { try await importPetsReaction(nil, store: store) }
            }
            try await process(original("kitten plays"), store: store, pipeline: pipeline(store, effects, model: petsModel))
            #expect(try await day(store)?.interests == ["pets": 1])
            #expect(effects.events == [.react(1, "🐾"), .react(1, "🌿")])
        }
    }

    @Test func dossierSpellingYieldsToPersonalSpelling() async throws {
        try await withDossier { store, _ in
            try await store.updateSettings(for: 7) {
                $0.dossierReactions = [.init(interest: "pets", reaction: "🇾🇺🇲")]
                $0.reactions = [try UserReactionRule(userID: 33, reaction: "🇭🇮", chance: 100)]
            }
            let model = TopicScoring(state: { .ready }, similarities: { _, examples in examples.map { $0 == "cats" ? 1 : 0 } })
            let effects = DossierEffects()
            try await process(original("happy cats"), store: store, pipeline: pipeline(store, effects, model: model))
            #expect(effects.events == [.react(1, "🇭"), .react(1, "🇮")])
            #expect(try await day(store)?.interests == ["pets": 1])
        }
    }

    @Test func writeFailureIsPrivate() async throws {
        try await withDossier { store, db in
            try await db.withSQL { sql in
                _ = try await sql.query("CREATE TRIGGER reject_activity BEFORE INSERT ON dossier_days BEGIN SELECT RAISE(ABORT,'offline failure'); END")
            }
            let effects = DossierEffects(), engine = pipeline(store, effects)
            try await process(original("private message"), store: store, pipeline: engine)
            #expect(effects.events == [.diagnostic("Could not record dossier totals for guild 7.")])
            #expect(try await day(store) == nil)
        }
    }
}
