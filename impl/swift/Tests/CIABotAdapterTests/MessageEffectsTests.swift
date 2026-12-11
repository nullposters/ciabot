import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private typealias JSONObject = [String: Any]

@Test("Fixed links and tracking stickers use separate replies to the surviving message with all pings disabled")
private func fixedLinkAndStickerRequests() async throws {
    let client = RecordingDiscordClient([.init(), .init(), .init()])
    let effects = DiscordMessageEffects(client: client)
    let content = "https://example.com/@everyone\nhttps://example.com/<@123>"
    try await effects.reply(channelID: 21, messageID: 41, content: content)
    try await effects.suppress(channelID: 21, messageID: 41, flags: 32)
    try await effects.sticker(channelID: 21, messageID: 41, stickerID: 77)

    let calls = await client.calls
    try #require(calls.count == 3)
    for call in [calls[0], calls[2]] {
        guard case let .api(.createMessage(channel)) = call.request.endpoint else {
            Issue.record("Expected a channel message"); return
        }
        #expect(channel.rawValue == "21")
        let body = try call.json(as: JSONObject.self)
        let reference = try #require(body["message_reference"] as? JSONObject)
        #expect(reference["channel_id"] as? String == "21" && reference["message_id"] as? String == "41")
        #expect(reference["fail_if_not_exists"] as? Bool == true)
        let mentions = try #require(body["allowed_mentions"] as? JSONObject)
        #expect(mentions["parse"] as? [String] == [])
        #expect(mentions["users"] == nil && mentions["roles"] == nil)
        #expect(mentions["replied_user"] as? Bool == false)
    }
    let links = try calls[0].json(as: JSONObject.self)
    #expect(links["content"] as? String == content && links["sticker_ids"] == nil)
    let sticker = try calls[2].json(as: JSONObject.self)
    #expect(Set(sticker.keys) == ["sticker_ids", "message_reference", "allowed_mentions"])
    #expect(sticker["sticker_ids"] as? [String] == ["77"])
    guard case let .api(.updateMessage(channel, message)) = calls[1].request.endpoint else {
        Issue.record("Expected an edit of the replied-to message"); return
    }
    #expect(channel.rawValue == "21" && message.rawValue == "41")
    #expect(try calls[1].json(as: [String: UInt64].self) == ["flags": 36])
}

@Test("The reaction endpoint encodes Unicode paths and sends custom emoji as name and ID")
private func reactionRequests() async throws {
    let cases = [
        ("🇧", "🇧"), ("#️⃣", "#️⃣"), ("λπ", "λπ"), ("<:wave:123>", "wave:123"), ("<a:dance:456>", "dance:456"),
    ]
    let client = RecordingDiscordClient(Array(repeating: .init(204), count: cases.count))
    let effects = DiscordMessageEffects(client: client)
    for (value, _) in cases {
        let emoji = try #require(try ReactionValue(value).reactions.first)
        try await effects.react(channelID: 22, messageID: 42, emoji: emoji)
    }
    let calls = await client.calls
    try #require(calls.count == cases.count)
    for (call, sample) in zip(calls, cases) {
        guard case let .api(endpoint) = call.request.endpoint,
              case let .addMessageReaction(channel, message, emoji) = endpoint else {
            Issue.record("Expected an add-own-reaction endpoint"); return
        }
        #expect(channel.rawValue == "22" && message.rawValue == "42" && emoji == sample.1)
        #expect(endpoint.httpMethod.rawValue == "PUT" && call.payload == nil)
        #expect(endpoint.url.removingPercentEncoding?.hasSuffix("/channels/22/messages/42/reactions/\(sample.1)/@me") == true)
        #expect(!endpoint.url.contains("#"))
    }
}

@Test("Effect failures report the message, channel and status without leaking upstream bodies or message text")
private func effectDiagnostics() async throws {
    let secret = "dummy-sensitive-content"
    let client = RecordingDiscordClient(Array(repeating: .init(403, json: secret), count: 4))
    await confirmation("Each failed request is logged", expectedCount: 4) { logged in
        let effects = DiscordMessageEffects(client: client) { entry in
            #expect(entry.contains("message 41") && entry.contains("channel 21") && entry.contains("HTTP 403"))
            #expect(!entry.contains(secret))
            logged()
        }
        await #expect(throws: DiscordMessageEffects.DeliveryError.failed) {
            try await effects.reply(channelID: 21, messageID: 41, content: secret)
        }
        await #expect(throws: DiscordMessageEffects.DeliveryError.failed) {
            try await effects.suppress(channelID: 21, messageID: 41, flags: 0)
        }
        await #expect(throws: DiscordMessageEffects.DeliveryError.failed) {
            try await effects.sticker(channelID: 21, messageID: 41, stickerID: 77)
        }
        await #expect(throws: DiscordMessageEffects.DeliveryError.failed) {
            try await effects.react(channelID: 21, messageID: 41, emoji: "🥁")
        }
    }
    #expect(await client.calls.count == 4)
}
