import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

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
      arguments: [false, true])
private func gatewayDelivery(rollbackFails: Bool) async throws {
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
        let listed = #"[{"id":"55","type":1,"channel_id":"20","name":"CIABot","token":"dummy","user":{"id":"100","username":"test","discriminator":"0"}}]"#
        var replies: [RecordingDiscordClient.Reply] = [.init(json: listed), .init(json: #"{"id":"88","channel_id":"22"}"#)]
        if rollbackFails {
            replies += [.init(403), .init(403)]
        } else {
            replies += [.init(204), .init(), .init(204)]
        }
        let client = RecordingDiscordClient(replies)
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100, diagnostic: { _ in })
        let message = GatewayMessage(
            guildID: 10, channelID: 22, messageID: 33, authorID: 44, content: "js https://x.com/p?q=0",
            parentID: 20, permissions: .init(
                viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessagesInThreads: true,
                embedLinks: true, addReactions: true
            ), username: "author", defaultAvatarURL: "https://cdn.discordapp.com/embed/avatars/0.png"
        )
        let eligibility = try #require(MessageEligibility.evaluate(message, settings: settings, now: Date()))
        await pipeline.handle(message, settings: settings, eligibility: eligibility)

        let entries = try await store.leaderboard("js", for: 10).entries
        #expect(entries.count == 1 && entries.first?.userID == 44 && entries.first?.count == 1)
        let calls = await client.calls
        try #require(calls.count == (rollbackFails ? 4 : 5))
        guard case let .api(.listChannelWebhooks(channel)) = calls[0].request.endpoint,
              case let .api(.executeWebhook(webhook, _)) = calls[1].request.endpoint,
              case let .api(.deleteMessage(originalChannel, original)) = calls[2].request.endpoint else {
            Issue.record("Expected a webhook lookup, post, then original delete")
            return
        }
        #expect(channel.rawValue == "20" && webhook.rawValue == "55")
        #expect(originalChannel.rawValue == "22" && original.rawValue == "33")
        let body = try calls[1].json(as: [String: Any].self)
        let text = try #require(body["content"] as? String)
        #expect(text.wholeMatch(of: #/`X` https:\/\/fxtwitter\.com\/p\?q=[0-9]/#) != nil)
        if rollbackFails {
            guard case let .api(.deleteWebhookMessage(hook, _, message)) = calls[3].request.endpoint else {
                Issue.record("Expected the rollback to be the final request")
                return
            }
            #expect(hook.rawValue == "55" && message.rawValue == "88")
        } else {
            guard case let .api(.createMessage(stickerChannel)) = calls[3].request.endpoint,
                  case let .api(.addMessageReaction(reactionChannel, target, emoji)) = calls[4].request.endpoint else {
                Issue.record("Expected a sticker and a tally reaction on the replay")
                return
            }
            let sticker = try calls[3].json(as: [String: Any].self)
            #expect((sticker["message_reference"] as? [String: Any])?["message_id"] as? String == "88")
            #expect(sticker["sticker_ids"] as? [String] == ["99"])
            #expect(stickerChannel.rawValue == "22" && reactionChannel.rawValue == "22")
            #expect(target.rawValue == "88" && emoji == "🔎")
        }
    }
}
