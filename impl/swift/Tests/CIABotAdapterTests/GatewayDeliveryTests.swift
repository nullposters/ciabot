import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private func messageResponse(id: String, content: String, webhookID: String? = nil) throws -> RecordingDiscordClient.Reply {
    var record: [String: Any] = [
        "id": id, "channel_id": "22", "guild_id": "10", "type": 0, "content": content,
        "author": ["id": webhookID ?? "44", "username": "author", "discriminator": "0",
                   "avatar": "avatar-hash", "bot": webhookID != nil] as [String: Any],
        "timestamp": "2026-01-02T03:04:05.000000+00:00", "edited_timestamp": NSNull(),
        "tts": false, "mention_everyone": false, "mention_roles": [], "mentions": [], "pinned": false,
        "attachments": [], "embeds": [], "flags": 0,
    ]
    record["webhook_id"] = webhookID
    return .init(json: String(decoding: try JSONSerialization.data(withJSONObject: record), as: UTF8.self))
}

private func withDeliveryStore(_ body: (GuildStore) async throws -> Void) async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    let startup = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "STATE_DIRECTORY": directory.path])
    let store = try await GuildStore.open(settings: startup)
    do {
        try await body(store)
    } catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

@Test("The gateway's production adapters send exactly one combined replay and target only a confirmed survivor",
      arguments: [false, true], [false, true])
private func gatewayDelivery(rollbackFails: Bool, inThread: Bool) async throws {
    try await withDeliveryStore { store in
        _ = try await store.observe(10)
        try await store.updateSettings(for: 10) {
            $0.words = [MatchTerm(text: "js")]
            $0.baseChance = 100
            $0.maxChance = 100
            $0.styles = ["X"]
            $0.trackingSticker = 99
        }
        try await store.updateTally("js", for: 10) { old in
            try TallyDefinition(name: old.name, words: old.words, reaction: "🔎", skipURLs: false)
        }
        let settings = try await store.settings(for: 10)
        let webhookChannel = inThread ? "20" : "22"
        let listed = #"[{"id":"55","type":1,"channel_id":"\#(webhookChannel)","name":"CIABot","token":"dummy","user":{"id":"100","username":"test","discriminator":"0"}}]"#
        let originalText = "js https://x.com/p?q=%30&s=20"
        let replayText = "`X` https://fxtwitter.com/p?q=%30"
        let originalRecord = try messageResponse(id: "33", content: originalText)
        let replayRecord = try messageResponse(id: "88", content: replayText, webhookID: "55")
        var replies: [RecordingDiscordClient.Reply] = [.init(json: listed), replayRecord, originalRecord, replayRecord]
        if rollbackFails {
            replies += [.init(403), .init(403), .init(403)]
        } else {
            replies += [.init(204), .init(), .init(204)]
        }
        let client = RecordingDiscordClient(replies)
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100, diagnostic: { _ in })
        let message = GatewayMessage(
            guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: originalText,
            parentID: inThread ? 20 : nil, permissions: .init(
                viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true, sendMessagesInThreads: true,
                embedLinks: true, addReactions: true
            ), username: "author", defaultAvatarURL: "https://cdn.discordapp.com/embed/avatars/0.png"
        )
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        let entries = try await store.leaderboard("js", for: 10).entries
        #expect(entries.count == 1 && entries.first?.userID == 44 && entries.first?.count == 1)
        let calls = await client.calls
        try #require(calls.count == 7)
        guard case let .api(.listChannelWebhooks(channel)) = calls[0].request.endpoint,
              case let .api(.executeWebhook(webhook, _)) = calls[1].request.endpoint,
              case let .api(.getMessage(sourceChannel, sourceID)) = calls[2].request.endpoint,
              case let .api(.getMessage(replayChannel, replayID)) = calls[3].request.endpoint,
              case let .api(.deleteMessage(originalChannel, original)) = calls[4].request.endpoint else {
            Issue.record("Expected a webhook lookup and post, verification of both messages, then original delete")
            return
        }
        #expect(channel.rawValue == webhookChannel && webhook.rawValue == "55")
        #expect(originalChannel.rawValue == "22" && original.rawValue == "33")
        #expect(sourceChannel == originalChannel && sourceID == original)
        #expect(replayChannel == originalChannel && replayID.rawValue == "88")
        let body = try calls[1].json(as: [String: Any].self)
        let text = try #require(body["content"] as? String)
        #expect(text == replayText)
        #expect(body["username"] as? String == "author")
        #expect(body["avatar_url"] as? String == message.defaultAvatarURL)
        #expect(body["embeds"] == nil)
        if rollbackFails {
            guard case let .api(.deleteMessage(cleanupChannel, cleanupID)) = calls[5].request.endpoint,
                  case let .api(.deleteWebhookMessage(hook, _, message)) = calls[6].request.endpoint else {
                Issue.record("Expected cleanup of the verified replay through the channel and webhook")
                return
            }
            #expect(cleanupChannel == originalChannel && cleanupID == replayID)
            #expect(hook.rawValue == "55" && message == replayID)
        } else {
            guard case let .api(.createMessage(stickerChannel)) = calls[5].request.endpoint,
                  case let .api(.addMessageReaction(reactionChannel, target, emoji)) = calls[6].request.endpoint else {
                Issue.record("Expected a sticker and a tally reaction on the replay")
                return
            }
            let sticker = try calls[5].json(as: [String: Any].self)
            #expect((sticker["message_reference"] as? [String: Any])?["message_id"] as? String == "88")
            #expect(sticker["sticker_ids"] as? [String] == ["99"])
            #expect(stickerChannel.rawValue == "22" && reactionChannel.rawValue == "22")
            #expect(target.rawValue == "88" && emoji == "🔎")
        }
    }
}

@Test("A deleted replay redirects the fallback link, preview suppression and reactions to the verified original")
private func deletedReplayFallback() async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.enabled = false
        settings.reactions = [try .init(userID: 44, reaction: "👀", chance: 100)]
        try await store.updateTally("js", for: 10) { old in
            try TallyDefinition(name: old.name, words: old.words, reaction: "🔎", skipURLs: false)
        }
        let text = "js https://x.com/p?s=20"
        let posted = try messageResponse(id: "88", content: "js https://fxtwitter.com/p", webhookID: "55")
        let listed = #"[{"id":"55","type":1,"channel_id":"22","name":"CIABot","token":"dummy","user":{"id":"100","username":"test","discriminator":"0"}}]"#
        let client = try RecordingDiscordClient([
            .init(json: listed), posted, messageResponse(id: "33", content: text),
            .init(404, json: #"{"code":10008,"message":"Unknown Message"}"#), .init(), .init(), .init(204), .init(204),
        ])
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store,
                                                  botUserID: 100, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: text,
            permissions: .init(viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true,
                               embedLinks: true, addReactions: true),
            username: "author", defaultAvatarURL: "https://cdn.discordapp.com/embed/avatars/0.png",
            replayIsPresent: { $0 != 88 })
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        let calls = await client.calls
        try #require(calls.count == 8)
        guard case let .api(.getMessage(_, original)) = calls[2].request.endpoint,
              case let .api(.deleteMessage(_, replay)) = calls[3].request.endpoint,
              case .api(.createMessage) = calls[4].request.endpoint,
              case let .api(.updateMessage(_, target)) = calls[5].request.endpoint else {
            Issue.record("Expected source verification, replay cleanup, link reply and preview suppression")
            return
        }
        #expect(original.rawValue == "33" && replay.rawValue == "88" && target == original)
        let reply = try calls[4].json(as: [String: Any].self)
        #expect(reply["content"] as? String == "https://fxtwitter.com/p")
        #expect((reply["message_reference"] as? [String: Any])?["message_id"] as? String == "33")
        for (call, expected) in zip(calls.suffix(2), ["🔎", "👀"]) {
            guard case let .api(.addMessageReaction(_, id, emoji)) = call.request.endpoint else {
                Issue.record("Expected a reaction on the original"); return
            }
            #expect(id == original && emoji == expected)
        }
    }
}

private actor Fetches: VideoFetcher {
    private(set) var urls: [String] = []
    private let action: @Sendable () -> Void
    init(action: @escaping @Sendable () -> Void = {}) { self.action = action }
    func fetch(_ url: String, limit: Int) async throws -> Video {
        urls.append(url)
        action()
        #expect(limit == 50 << 20)
        if url.hasSuffix("/photo") { throw URLError(.cannotDecodeContentData) }
        return Video(bytes: Data(url.utf8))
    }
}

private final class GatewayDraws: @unchecked Sendable {
    private let lock = NSLock()
    private var draws = [Int]()
    var bounds: [Int] { lock.withLock { draws } }
    func roll(_ bound: Int) -> Int { lock.withLock { draws.append(bound) }; return 0 }
}

@Test("One video succeeds, one upload fails, one photo falls back and suppression requires full coverage",
      arguments: [false, true])
private func gatewayMediaDelivery(residualFails: Bool) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = .reply
        settings.talliesEnabled = false
        settings.enabled = false
        settings.trackingSticker = 99
        let fetcher = Fetches()
        var replies: [RecordingDiscordClient.Reply] = [.init(), .init(403), .init(residualFails ? 403 : 200)]
        if !residualFails { replies.append(.init()) }
        replies.append(.init())
        let client = RecordingDiscordClient(replies)
        let draws = GatewayDraws()
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: fetcher, draw: draws.roll, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44,
            content: "https://instagram.com/a?igsh=%30 https://instagram.com/b https://instagram.com/photo", boostTier: 2,
            permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, attachFiles: true))
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        #expect(await fetcher.urls == ["a", "b", "photo"].map { "https://instagram.com/" + $0 })
        let calls = await client.calls
        try #require(calls.count == replies.count)
        for call in calls.prefix(2) {
            let body = try call.json(as: [String: Any].self)
            #expect(body["content"] == nil && call.files.count == 1)
            #expect((body["message_reference"] as? [String: Any])?["message_id"] as? String == "33")
            #expect((body["allowed_mentions"] as? [String: Any])?["parse"] as? [String] == [])
        }
        let body = try calls[2].json(as: [String: Any].self)
        #expect(body["content"] as? String == "https://kkinstagram.com/b\nhttps://kkinstagram.com/photo")
        if !residualFails { #expect(try calls[3].json(as: [String: Int].self)["flags"] == 4) }
        #expect(try calls[calls.count - 1].json(as: [String: Any].self)["sticker_ids"] as? [String] == ["99"])
        #expect(draws.bounds == [100])
    }
}

@Test("Missing Attach Files and replace fallback never fetch, even if the embed rule uploads", arguments: [false, true])
private func gatewayNoFetch(replace: Bool) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = replace ? .replace : .reply
        settings.enabled = false
        let fetcher = Fetches()
        let client = RecordingDiscordClient([.init()])
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store,
            botUserID: 100, fetcher: fetcher, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: "https://instagram.com/a",
            permissions: .init(sendMessages: true, embedLinks: true, attachFiles: replace))
        try await pipeline.handle(message, settings: settings, eligibility: #require(MessageEligibility.evaluate(message, settings: settings, now: Date())))
        #expect(await fetcher.urls.isEmpty)
        let calls = await client.calls
        try #require(calls.count == 1)
        #expect(try calls[0].json(as: [String: Any].self)["content"] as? String == "https://kkinstagram.com/a")
    }
}

@Test("A lost sticker response starts no cooldown and the exact cooldown boundary rolls again")
private func gatewayStickerCooldown() async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = .reply
        settings.enabled = false
        settings.talliesEnabled = false
        settings.trackingSticker = 99
        settings.trackingStickerCooldown = 60
        let draws = GatewayDraws()
        let client = RecordingDiscordClient([.init(), .lostResponse] + Array(repeating: .init(), count: 9))
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
            draw: draws.roll, diagnostic: { _ in })
        for (guild, author, time) in [(10,44,0), (10,44,1), (10,44,60), (10,45,60), (11,44,60), (10,44,61)] {
            let message = GatewayMessage(guildID: UInt64(guild), channelID: 22, messageID: 33, authorID: UInt64(author),
                content: "https://x.com/a?t=z", timestamp: Date(timeIntervalSince1970: Double(time)),
                permissions: .init(sendMessages: true, embedLinks: true))
            let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
            await pipeline.handle(message, settings: settings, eligibility: eligibility)
        }
        #expect(draws.bounds == Array(repeating: 100, count: 5))
        #expect(await client.calls.count == 11)
    }
}

@Test("A keyword cover-up shares one replay with link fixes and tally-first reaction arbitration")
private func gatewayRandomRedactionDelivery() async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.randomMode = .keywords
        settings.randomChance = 10_000
        settings.randomWordChance = 0
        settings.styles = ["X"]
        settings.reactions = [try .init(userID: 44, reaction: "🇬", chance: 100), try .init(userID: 44, reaction: "👀", chance: 100)]
        try await store.createTally(TallyDefinition(name: "pets", words: [], reaction: "🇰🇸", topic: ["kitten"]), for: 10)
        let model = TopicScoring(state: { .ready }, similarities: { _, terms in terms.map { $0 == "kitten" ? 1 : 0 } })
        let source = "kitten sleeps https://x.com/p"
        let output = "\u{60}X\u{60} sleeps https://fxtwitter.com/p"
        let posted = try messageResponse(id: "88", content: output, webhookID: "55")
        let listed = #"[{"id":"55","type":1,"channel_id":"22","name":"CIABot","token":"dummy","user":{"id":"100","username":"test","discriminator":"0"}}]"#
        let client = try RecordingDiscordClient([.init(json: listed), posted, messageResponse(id: "33", content: source), posted,
                                                  .init(204), .init(204), .init(204), .init(204)])
        let draws = GatewayDraws()
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
            topicModel: model, draw: draws.roll, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: source,
            permissions: .init(viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true,
                               embedLinks: true, addReactions: true),
            username: "author", defaultAvatarURL: "https://cdn.discordapp.com/embed/avatars/0.png")
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        let calls = await client.calls
        try #require(calls.count == 8)
        #expect(try calls[1].json(as: [String: Any].self)["content"] as? String == output)
        for (call, expected) in zip(calls.suffix(3), ["🇰", "🇸", "👀"]) {
            guard case let .api(.addMessageReaction(_, id, emoji)) = call.request.endpoint else {
                Issue.record("Expected reaction on the survivor"); return
            }
            #expect(id.rawValue == "88" && emoji == expected)
        }
        #expect(try await store.leaderboard("pets", for: 10).entries.first?.userID == 44)
        #expect(draws.bounds == [10_000, 10_000, 1, 100, 100])
    }
}

private final class DeliveryVersion: @unchecked Sendable {
    private let lock = NSLock()
    private var current = true
    func invalidate() { lock.withLock { current = false } }
    func valid() -> Bool { lock.withLock { current } }
}

@Test("A change while fetching prevents upload, fallback and follow-up requests on either survivor",
      arguments: [false, true])
private func gatewayInvalidatedVideo(replaced: Bool) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = .reply
        settings.randomChance = replaced ? 10_000 : 0
        settings.randomWordChance = 10_000
        settings.styles = ["X"]
        settings.trackingSticker = 99
        settings.reactions = [try .init(userID: 44, reaction: "👀", chance: 100)]
        let version = DeliveryVersion()
        let fetcher = Fetches { version.invalidate() }
        let client = RecordingDiscordClient()
        let pipeline = MessagePipeline(store: store, effects: DiscordMessageEffects(client: client), replay: { _, _ in
            #expect(replaced)
            return .replaced(messageID: 88)
        }, diagnostic: { _ in }, fetcher: fetcher, draw: { _ in 0 })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44,
            content: "hello https://instagram.com/a?igsh=z", boostTier: 2,
            permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, addReactions: true, attachFiles: true),
            replayIsPresent: { $0 == 88 && version.valid() }, isCurrent: { replaced || version.valid() })
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        #expect(await fetcher.urls == ["https://instagram.com/a"])
        #expect(await client.calls.isEmpty)
    }
}

@Test("A video-only fix suppresses previews before its sticker, with no empty text reply")
private func gatewayVideoOnly() async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = .reply
        settings.randomChance = 0
        settings.trackingSticker = 99
        let client = RecordingDiscordClient([.init(), .init(), .init()])
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: Fetches(), draw: { _ in 0 }, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44,
            content: "https://instagram.com/a?igsh", boostTier: 2,
            permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, attachFiles: true))
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        let calls = await client.calls
        try #require(calls.count == 3)
        #expect(calls[0].files.count == 1)
        #expect(try calls[1].json(as: [String: Int].self)["flags"] == 4)
        #expect(try calls[2].json(as: [String: Any].self)["sticker_ids"] as? [String] == ["99"])
    }
}

@Test("A replacement cleans arbitrary and Facebook links in place and stickers the verified replay")
private func gatewayTrackingReplacement() async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.enabled = false
        settings.trackingSticker = 99
        let source = """
            Read (https://news.example/story?edition=CA&utm_source=chat&tag=a%2Fb#notes).
            Then https://www.facebook.com/reel/12345?fbclid=abc or https://www.facebook.com/share/r/AbCd/?mibextid=def
            Watch https://www.facebook.com/watch/?fbclid=abc&v=24680 at lunch.
            """
        let expected = """
            Read (https://news.example/story?edition=CA&tag=a%2Fb#notes).
            Then https://facecot.com/reel/12345 or https://facecot.com/share/r/AbCd/
            Watch https://facecot.com/watch/?v=24680 at lunch.
            """
        let posted = try messageResponse(id: "88", content: expected, webhookID: "55")
        let listed = #"[{"id":"55","type":1,"channel_id":"22","name":"CIABot","token":"dummy","user":{"id":"100","username":"test","discriminator":"0"}}]"#
        let client = try RecordingDiscordClient([.init(json: listed), posted, messageResponse(id: "33", content: source),
                                                 posted, .init(204), .init()])
        let fetcher = Fetches()
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: fetcher, draw: { _ in 0 }, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: source, boostTier: 2,
            permissions: .init(viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true,
                               embedLinks: true, attachFiles: true),
            username: "author", defaultAvatarURL: "https://cdn.discordapp.com/embed/avatars/0.png")
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        #expect(await fetcher.urls.isEmpty)
        let calls = await client.calls
        try #require(calls.count == 6)
        #expect(try calls[1].json(as: [String: Any].self)["content"] as? String == expected)
        guard case let .api(.deleteMessage(_, id)) = calls[4].request.endpoint else {
            Issue.record("Expected deletion of the verified original before sending the sticker")
            return
        }
        #expect(id.rawValue == "33")
        let sticker = try calls[5].json(as: [String: Any].self)
        #expect(sticker["sticker_ids"] as? [String] == ["99"])
        #expect((sticker["message_reference"] as? [String: Any])?["message_id"] as? String == "88")
    }
}

@Test("Reply mode uploads Facebook media from cleaned source URLs and sends remaining links in order",
      arguments: [false, true])
private func gatewayFacebookMediaReply(hasUnfixedPreview: Bool) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.embedsMode = .reply
        settings.enabled = false
        settings.trackingSticker = 99
        let fetcher = Fetches()
        // The watch upload is refused, so its link belongs in the reply alongside the article.
        var replies: [RecordingDiscordClient.Reply] = [.init(), .init(), .init(403), .init()]
        if !hasUnfixedPreview { replies.append(.init()) }
        replies.append(.init())
        let client = RecordingDiscordClient(replies)
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: fetcher, draw: { _ in 0 }, diagnostic: { _ in })
        let source = """
            http://www.facebook.com/reel/12345?fbclid=a
            https://news.example/story?utm_medium=chat&page=2#notes
            https://www.facebook.com/share/r/AbCd/?mibextid=b
            http://m.facebook.com/watch/?fbclid=c&v=24680
            """ + (hasUnfixedPreview ? "\nhttps://news.example/untouched?page=3" : "")
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: source, boostTier: 2,
            permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, attachFiles: true))
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        let sources = ["https://www.facebook.com/reel/12345", "https://www.facebook.com/share/r/AbCd/",
                       "https://m.facebook.com/watch/?v=24680"]
        #expect(await fetcher.urls == sources)
        let calls = await client.calls
        try #require(calls.count == replies.count)
        for (call, url) in zip(calls.prefix(3), sources) {
            let file = try #require(call.files.first)
            #expect(String(decoding: file.data.readableBytesView, as: UTF8.self) == url)
            let body = try call.json(as: [String: Any].self)
            #expect(body["content"] == nil)
            #expect((body["message_reference"] as? [String: Any])?["message_id"] as? String == "33")
        }
        let links = try calls[3].json(as: [String: Any].self)
        #expect(links["content"] as? String == "https://news.example/story?page=2#notes\nhttps://facecot.com/watch/?v=24680")
        if !hasUnfixedPreview {
            #expect(try calls[4].json(as: [String: Int].self)["flags"] == 4)
        }
        let sticker = try calls[calls.count - 1].json(as: [String: Any].self)
        #expect(sticker["sticker_ids"] as? [String] == ["99"])
        #expect((sticker["message_reference"] as? [String: Any])?["message_id"] as? String == "33")
    }
}

@Test("Disabling embeds skips universal cleanup and Facebook delivery", arguments: [EmbedsMode.reply, .replace])
private func gatewayTrackingEmbedsDisabled(mode: EmbedsMode) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.enabled = false
        settings.embedsEnabled = false
        settings.embedsMode = mode
        settings.trackingSticker = 99
        let fetcher = Fetches()
        let client = RecordingDiscordClient()
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: fetcher, draw: { _ in 0 }, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44,
            content: "https://news.example/story?utm_source=chat https://www.facebook.com/reel/12345?fbclid=abc",
            boostTier: 2, permissions: .init(viewChannel: true, manageMessages: true, manageWebhooks: true,
                                             sendMessages: true, embedLinks: true, attachFiles: true))
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)
        #expect(await fetcher.urls.isEmpty)
        #expect(await client.calls.isEmpty)
    }
}

@Test("A cleanup-only link earns a sticker and suppresses previews after its reply succeeds", arguments: [false, true])
private func gatewayCleanupOnlyReply(delivered: Bool) async throws {
    try await withDeliveryStore { store in
        var settings = try await store.observe(10)
        settings.enabled = false
        settings.embedsMode = .reply
        settings.trackingSticker = 99
        let replies: [RecordingDiscordClient.Reply] = delivered ? [.init(), .init(), .init()] : [.init(403)]
        let client = RecordingDiscordClient(replies)
        let fetcher = Fetches()
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                                  fetcher: fetcher, draw: { _ in 0 }, diagnostic: { _ in })
        let message = GatewayMessage(guildID: 10, channelID: 22, messageID: 33, authorID: 44,
            content: "https://news.example/story?utm_source=friend&fbclid=abc#notes", boostTier: 2,
            permissions: .init(manageMessages: true, sendMessages: true, embedLinks: true, attachFiles: true))
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        #expect(await fetcher.urls.isEmpty)
        let calls = await client.calls
        try #require(calls.count == replies.count)
        #expect(try calls[0].json(as: [String: Any].self)["content"] as? String == "https://news.example/story#notes")
        if delivered {
            #expect(try calls[1].json(as: [String: Int].self)["flags"] == 4)
            #expect(try calls[2].json(as: [String: Any].self)["sticker_ids"] as? [String] == ["99"])
        }
    }
}
