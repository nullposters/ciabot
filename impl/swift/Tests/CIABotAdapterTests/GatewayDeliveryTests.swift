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
        // Percent escapes are preserved by the fake-query rule, so Discord's readback can match exactly.
        let originalText = "js https://x.com/p?q=%30"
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
