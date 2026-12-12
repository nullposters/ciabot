import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private typealias Reply = RecordingDiscordClient.Reply
private typealias Call = RecordingDiscordClient.Call
private typealias JSON = [String: Any]

private let replayBody = "> ↪ Replying to <@123>: https://discord.com/channels/1/2/3\n@everyone <@&456>"
private let dummyToken = "dummy-webhook-credential"
private let avatarURL = "https://cdn.invalid/avatar.png"
private let originalText = "original content"

private func post(_ id: Int = 800, channel: Int = 31, hook: Int = 9) -> Reply {
    Reply(json: #"{"id":"\#(id)","channel_id":"\#(channel)","webhook_id":"\#(hook)","author":{"id":"\#(hook)","username":"agent","discriminator":"0000","avatar":"copied-avatar"}}"#)
}

private func message(_ id: Int, channel: Int, content: String, hook: Int? = nil, fields: JSON = [:]) -> Reply {
    var json: JSON = [
        "id": String(id), "channel_id": String(channel), "content": content, "type": 0,
        "timestamp": "2026-02-12T10:00:00+00:00", "edited_timestamp": NSNull(), "tts": false,
        "pinned": false, "mention_everyone": false, "mentions": [], "mention_roles": [], "attachments": [], "embeds": [],
        "author": ["id": "88", "username": "username", "discriminator": "0"],
    ]
    if let hook {
        json["webhook_id"] = String(hook)
        json["author"] = ["id": String(hook), "username": "agent", "discriminator": "0000", "avatar": "copied-avatar"]
    }
    json.merge(fields) { _, new in new }
    return Reply(json: String(decoding: try! JSONSerialization.data(withJSONObject: json), as: UTF8.self))
}

private func verified(_ original: Int = 700, copy: Int = 800, channel: Int = 31, hook: Int = 9, body: String = replayBody) -> [Reply] {
    [message(original, channel: channel, content: originalText), message(copy, channel: channel, content: body, hook: hook)]
}

private func completed(_ original: Int = 700, copy: Int = 800, channel: Int = 31, hook: Int = 9, body: String = replayBody) -> [Reply] {
    [post(copy, channel: channel, hook: hook)] + verified(original, copy: copy, channel: channel, hook: hook, body: body) + [Reply(204)]
}
private let posted = post()
private let denied = Reply(403, json: #"{"code":50013,"message":"dummy-sensitive-upstream-error"}"#)
private let unknownMessage = Reply(404, json: #"{"code":10008,"message":"Unknown Message"}"#)
private let unknownWebhook = Reply(404, json: #"{"code":10015,"message":"Unknown Webhook"}"#)

private func source(
    channel: UInt64 = 31, parent: UInt64? = 30, message: UInt64 = 700,
    messages: Bool = true, webhooks: Bool = true, watchReplay: @escaping @Sendable (UInt64, String) -> Void = { _, _ in },
    replayIsPresent: @escaping @Sendable (UInt64) -> Bool = { _ in true },
    isCurrent: @escaping @Sendable () -> Bool = { true }
) -> ReplaySource {
    ReplaySource(channelID: channel, parentChannelID: parent, messageID: message, manageMessages: messages,
                 manageWebhooks: webhooks,
                 author: ReplayAuthor(username: "username", nickname: "agent", serverAvatarURL: avatarURL,
                                     defaultAvatarURL: "https://cdn.invalid/default.png"),
                 originalContent: originalText, originalAuthorID: 88, originalEditedAt: nil, isReply: false,
                 watchReplay: watchReplay, replayIsPresent: replayIsPresent, isCurrent: isCurrent)
}

private func hook(_ id: Int, channel: Int = 30, name: String = "CIABot", owner: Int = 100, type: Int = 1, token: String = dummyToken) -> String {
    #"{"id":"\#(id)","channel_id":"\#(channel)","type":\#(type),"name":"\#(name)","user":{"id":"\#(owner)","username":"bot","discriminator":"0"},"token":"\#(token)"}"#
}

private func list(_ hooks: [String]) -> Reply { Reply(json: "[" + hooks.joined(separator: ",") + "]") }

private final class ReplayLog: @unchecked Sendable {
    private let lock = NSLock()
    private var entries: [String] = []
    func append(_ entry: String) { lock.withLock { entries.append(entry) } }
    var text: String { lock.withLock { entries.joined(separator: "\n") } }
}

private func adapter(_ replies: [Reply]) -> (DiscordReplay, RecordingDiscordClient, ReplayLog) {
    let client = RecordingDiscordClient(replies)
    let log = ReplayLog()
    return (DiscordReplay(client: client, botUserID: 100, log: log.append), client, log)
}

/// Describe the endpoint and its non-secret IDs even if a test assertion fails.
private func operation(_ call: Call) -> String {
    switch call.request.endpoint {
    case let .api(.listChannelWebhooks(channel)): return "list \(channel.rawValue)"
    case let .api(.createWebhook(channel)): return "create \(channel.rawValue)"
    case let .api(.getWebhook(id)): return "check \(id.rawValue)"
    case let .api(.executeWebhook(id, _)): return "post \(id.rawValue)"
    case let .api(.getMessage(channel, message)): return "get \(channel.rawValue)/\(message.rawValue)"
    case let .api(.deleteMessage(channel, message)): return "delete \(channel.rawValue)/\(message.rawValue)"
    case let .api(.deleteWebhookMessage(id, _, message)): return "rollback \(id.rawValue)/\(message.rawValue)"
    default: return "unexpected endpoint"
    }
}

private func query(_ key: String, _ call: Call) -> String? { call.request.queries.first { $0.0 == key }?.1 }

private func usesCredential(_ call: Call, _ expected: String) -> Bool {
    switch call.request.endpoint {
    case let .api(.executeWebhook(_, token)), let .api(.deleteWebhookMessage(_, token, _)):
        return token == expected
    default: return false
    }
}

@Test("Thread replay reuses the bot's own incoming CIABot webhook and posts before deleting the original")
private func replayThreadAndReuse() async throws {
    let hooks = [hook(1, owner: 101), hook(2, type: 2), hook(3, name: "other"), hook(4, token: ""), hook(5)]
    let (delivery, client, _) = adapter([list(hooks)] + completed(hook: 5) + [Reply(json: hook(5))] +
                                        completed(701, copy: 801, channel: 32, hook: 5, body: "second"))
    #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(channel: 32, message: 701), body: "second") == .replaced(messageID: 801))
    let calls = await client.calls
    try #require(calls.map(operation) == ["list 30", "post 5", "get 31/700", "get 31/800", "delete 31/700",
                                          "check 5", "post 5", "get 32/701", "get 32/801", "delete 32/701"])
    let message = try calls[1].json(as: JSON.self)
    #expect(message["content"] as? String == replayBody)
    #expect(message["username"] as? String == "agent")
    #expect(message["avatar_url"] as? String == avatarURL && message["embeds"] == nil)
    let mentions = try #require(message["allowed_mentions"] as? JSON)
    #expect(mentions["parse"] as? [String] == [])
    #expect(mentions["replied_user"] as? Bool == false)
    #expect(mentions["roles"] == nil && mentions["users"] == nil)
    #expect(query("wait", calls[1]) == "true" && query("thread_id", calls[1]) == "31")
    #expect(query("thread_id", calls[6]) == "32")
    #expect(usesCredential(calls[1], dummyToken) && usesCredential(calls[6], dummyToken))
}

@Test("An ordinary channel posts the complete replay once with the author's webhook identity and leaves the copy unedited")
private func replayChannelCreates() async throws {
    let (delivery, client, _) = adapter([list([]), Reply(json: hook(8, channel: 40))] +
                                        completed(channel: 40, hook: 8))
    #expect(await delivery.deliver(source(channel: 40, parent: nil), body: replayBody) == .replaced(messageID: 800))
    let calls = await client.calls
    try #require(calls.map(operation) == ["list 40", "create 40", "post 8", "get 40/700", "get 40/800", "delete 40/700"])
    #expect(try calls[1].json(as: JSON.self)["name"] as? String == "CIABot")
    #expect(query("thread_id", calls[2]) == nil)
    #expect(query("wait", calls[2]) == "true")
    let payload = try calls[2].json(as: JSON.self)
    #expect(payload["content"] as? String == replayBody && payload["embeds"] == nil)
    #expect(payload["username"] as? String == "agent" && payload["avatar_url"] as? String == avatarURL)
    let mentions = try #require(payload["allowed_mentions"] as? JSON)
    #expect(mentions["parse"] as? [String] == [] && mentions["replied_user"] as? Bool == false)
    #expect(mentions["roles"] == nil && mentions["users"] == nil)
    #expect(usesCredential(calls[2], dummyToken))
}

@Test("Missing replay permissions and oversized bodies leave the original without HTTP calls")
private func replayPreconditions() async {
    for (messages, webhooks) in [(false, true), (true, false), (false, false)] {
        let (delivery, client, log) = adapter([])
        let result = await delivery.deliver(source(messages: messages, webhooks: webhooks), body: replayBody)
        #expect(result == .original(messageID: 700, reason: .missingPermissions))
        #expect(log.text.contains("Manage Messages") == !messages)
        #expect(log.text.contains("Manage Webhooks") == !webhooks)
        #expect(await client.calls.isEmpty)
    }
    let (delivery, client, _) = adapter([])
    let body = String(repeating: "e\u{301}", count: 1000) + "x"
    #expect(await delivery.deliver(source(), body: body) == .original(messageID: 700, reason: .tooLong))
    #expect(await client.calls.isEmpty)
}

@Test("Rejected posts and webhook setup failures retain the original and omit upstream credentials from diagnostics")
private func replayHTTPFailures() async {
    for (responses, expected, stage) in [
        ([denied], ["list 30"], "List"),
        ([list([]), denied], ["list 30", "create 30"], "Create"),
        ([list([hook(7)]), denied], ["list 30", "post 7"], "post"),
        ([list([hook(7)]), unknownMessage], ["list 30", "post 7"], "post"),
        ([list([hook(7)]), Reply(400, json: #"{"code":50035,"message":"Invalid form body"}"#)], ["list 30", "post 7"], "post"),
    ] {
        let (delivery, client, log) = adapter(responses)
        #expect(await delivery.deliver(source(channel: 30, parent: nil), body: replayBody) == .original(messageID: 700, reason: .postFailed))
        #expect(await client.calls.map(operation) == expected)
        #expect(log.text.contains(stage))
        #expect(!log.text.contains(dummyToken) && !log.text.contains("dummy-sensitive-upstream-error"))
    }
}

@Test("A stale webhook is forgotten and the post is retried once with a new address")
private func replayStaleHook() async throws {
    for gone in [unknownWebhook, Reply(401, json: #"{"code":50027,"message":"Invalid Webhook Token"}"#)] {
        let (delivery, client, _) = adapter([
            list([hook(5)]), gone, list([hook(5)]), Reply(json: hook(6, token: "new-dummy")),
        ] + completed(hook: 6))
        #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
        let calls = await client.calls
        try #require(calls.map(operation) == ["list 30", "post 5", "list 30", "create 30", "post 6", "get 31/700", "get 31/800", "delete 31/700"])
        #expect(usesCredential(calls[1], dummyToken) && usesCredential(calls[4], "new-dummy"))
    }
    let (delivery, client, _) = adapter([list([hook(5)]), unknownWebhook, list([hook(6)]), unknownWebhook])
    #expect(await delivery.deliver(source(), body: replayBody) == .original(messageID: 700, reason: .postFailed))
    #expect(await client.calls.map(operation) == ["list 30", "post 5", "list 30", "post 6"])
}

@Test("Failed webhook discovery can recover on a later message and caches stay local to each parent")
private func replayDiscoveryRecovery() async {
    let (delivery, client, _) = adapter([denied, list([hook(5)])] + completed(701, hook: 5, body: "later") +
                                        [list([hook(6, channel: 40)])] + completed(702, copy: 801, channel: 41, hook: 6, body: "other"))
    #expect(await delivery.deliver(source(), body: replayBody) == .original(messageID: 700, reason: .postFailed))
    #expect(await delivery.deliver(source(message: 701), body: "later") == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(channel: 41, parent: 40, message: 702), body: "other") == .replaced(messageID: 801))
    #expect(await client.calls.map(operation) == [
        "list 30", "list 30", "post 5", "get 31/701", "get 31/800", "delete 31/701",
        "list 40", "post 6", "get 41/702", "get 41/801", "delete 41/702",
    ])
}

@Test("Original deletion failure takes down the replay in its thread and reports both IDs if rollback fails")
private func replayRollback() async throws {
    for (rollback, expected) in [
        ([Reply(204)], ReplayOutcome.original(messageID: 700, reason: .rolledBack)),
        ([unknownMessage], .original(messageID: 700, reason: .rolledBack)),
        ([denied, Reply(204)], .original(messageID: 700, reason: .rolledBack)),
        ([denied, unknownMessage], .cleanupFailed(originalID: 700, replayID: 800)),
        ([denied, denied], .cleanupFailed(originalID: 700, replayID: 800)),
        ([Reply.lostResponse, Reply.lostResponse], .cleanupFailed(originalID: 700, replayID: 800)),
    ] {
        let (delivery, client, log) = adapter([list([hook(9)]), posted] + verified() + [denied] + rollback)
        #expect(await delivery.deliver(source(), body: replayBody) == expected)
        let calls = await client.calls
        let fallback = rollback.count == 2 ? ["rollback 9/800"] : []
        try #require(calls.map(operation) == ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700", "delete 31/800"] + fallback)
        if !fallback.isEmpty {
            #expect(query("thread_id", calls[6]) == "31")
            #expect(usesCredential(calls[6], dummyToken))
        }
        #expect(log.text.contains("700") && log.text.contains("800"))
        #expect(!log.text.contains(dummyToken) && !log.text.contains("dummy-sensitive-upstream-error"))
    }
    let (delivery, client, _) = adapter([list([hook(9)]), posted] + verified() + [unknownMessage, Reply(204)])
    #expect(await delivery.deliver(source(), body: replayBody) == .sourceChanged(originalID: 700))
    #expect(await client.calls.map(operation) == ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700", "delete 31/800"])
}

@Test("A lost post or delete response stops before another write could duplicate or lose the message")
private func replayAmbiguousResponses() async {
    for response in [Reply.lostResponse, Reply(204), Reply(json: #"{"id":"0"}"#), Reply(json: #"{"id":"800"}"#), Reply(502)] {
        let (delivery, client, _) = adapter([list([hook(9)]), response])
        #expect(await delivery.deliver(source(), body: replayBody) == .unconfirmedPost(originalID: 700))
        #expect(await client.calls.map(operation) == ["list 30", "post 9"])
    }
    for response in [Reply.lostResponse, Reply(504)] {
        let (delivery, client, _) = adapter([list([hook(9)]), posted] + verified() + [response])
        #expect(await delivery.deliver(source(), body: replayBody) == .unconfirmedDelete(originalID: 700, replayID: 800))
        #expect(await client.calls.map(operation) == ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700"])
    }
}

@Test("Concurrent messages share one webhook setup and post independently")
private func replayConcurrentSetup() async {
    // Either task can start after the other finishes setup and revalidate the cached hook.
    let client = RecordingDiscordClient([list([]), Reply(json: hook(800)), Reply(json: hook(800))])
    let writes = RecordingDiscordClient([denied, denied])
    let delivery = DiscordReplay(client: client, botUserID: 100, writeClient: writes, log: { _ in })
    async let first = delivery.deliver(source(channel: 30, parent: nil, message: 700), body: "first")
    async let second = delivery.deliver(source(channel: 30, parent: nil, message: 701), body: "second")
    let outcomes = await [first, second]
    #expect(outcomes == [.original(messageID: 700, reason: .postFailed), .original(messageID: 701, reason: .postFailed)])
    let operations = await client.calls.map(operation)
    #expect(operations.filter { $0 != "check 800" } == ["list 30", "create 30"])
    #expect(await writes.calls.map(operation) == ["post 800", "post 800"])
}

@Test("A moved or inaccessible cached webhook is rediscovered before sending another message's content")
private func revalidateMovedWebhook() async {
    for moved in [Reply(json: hook(9, channel: 40)), unknownWebhook, denied] {
        let (delivery, client, _) = adapter([list([hook(9)])] + completed(body: "first") +
                                            [moved, list([hook(10)])] + completed(701, copy: 801, hook: 10, body: "second"))
        #expect(await delivery.deliver(source(), body: "first") == .replaced(messageID: 800))
        #expect(await delivery.deliver(source(message: 701), body: "second") == .replaced(messageID: 801))
        #expect(await client.calls.map(operation) == [
            "list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700",
            "check 9", "list 30", "post 10", "get 31/701", "get 31/801", "delete 31/701",
        ])
    }
    let (delivery, client, _) = adapter([list([hook(9)])] + completed(body: "first") + [Reply(503)])
    #expect(await delivery.deliver(source(), body: "first") == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(message: 701), body: "second") == .original(messageID: 701, reason: .postFailed))
    #expect(await client.calls.map(operation) == ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700", "check 9"])
}

@Test("Moving a webhook during an ordinary post triggers cleanup in the returned channel and preserves the original")
private func misplacedPost() async throws {
    for (cleanup, outcome) in [
        ([Reply(204)], ReplayOutcome.original(messageID: 700, reason: .rolledBack)),
        ([denied, Reply(204)], .original(messageID: 700, reason: .rolledBack)),
        ([denied, unknownMessage, Reply(204)], .original(messageID: 700, reason: .rolledBack)),
        ([denied, denied, denied], .cleanupFailed(originalID: 700, replayID: 800)),
        ([Reply.lostResponse, unknownMessage, unknownMessage], .cleanupFailed(originalID: 700, replayID: 800)),
    ] {
        let (delivery, client, log) = adapter([list([hook(9)]), post(channel: 40)] + cleanup + [list([hook(10)])] +
                                             completed(701, copy: 801, channel: 30, hook: 10, body: "next"))
        #expect(await delivery.deliver(source(channel: 30, parent: nil), body: replayBody) == outcome)
        #expect(await delivery.deliver(source(channel: 30, parent: nil, message: 701), body: "next") == .replaced(messageID: 801))
        let calls = await client.calls
        let webhookDeletes = calls.filter { operation($0) == "rollback 9/800" }
        try #require(calls.map(operation) == ["list 30", "post 9", "delete 40/800"] +
                Array(repeating: "rollback 9/800", count: cleanup.count - 1) +
                ["list 30", "post 10", "get 30/701", "get 30/801", "delete 30/701"])
        let payload = try calls[1].json(as: JSON.self)
        #expect(payload["content"] as? String == replayBody && payload["username"] as? String == "agent" && payload["avatar_url"] as? String == avatarURL)
        #expect(webhookDeletes.map { query("thread_id", $0) } == Array(([nil, "40"] as [String?]).prefix(cleanup.count - 1)))
        #expect(webhookDeletes.allSatisfy { usesCredential($0, dummyToken) })
        #expect(log.text.contains("700") && log.text.contains("800") && !log.text.contains(dummyToken))
    }
}

/// Model a gateway edit or deletion arriving while an HTTP operation is in flight.
private final class ChangingReplaySource: @unchecked Sendable {
    private let lock = NSLock()
    private var current = true
    func isCurrent() -> Bool { lock.withLock { current } }
    func change() { lock.withLock { current = false } }
}

private struct ObservedReplayClient: DiscordClient {
    let recorder: RecordingDiscordClient
    let beforeSending: @Sendable (DiscordHTTPRequest) throws -> Void
    var appId: ApplicationSnowflake? { recorder.appId }

    func send(request: DiscordHTTPRequest) async throws -> DiscordHTTPResponse {
        try beforeSending(request)
        return try await recorder.send(request: request)
    }

    func send<E: Sendable & Encodable & ValidatablePayload>(
        request: DiscordHTTPRequest, payload: E
    ) async throws -> DiscordHTTPResponse {
        try beforeSending(request)
        return try await recorder.send(request: request, payload: payload)
    }

    func sendMultipart<E: Sendable & MultipartEncodable & ValidatablePayload>(
        request: DiscordHTTPRequest, payload: E
    ) async throws -> DiscordHTTPResponse {
        try beforeSending(request)
        return try await recorder.sendMultipart(request: request, payload: payload)
    }
}

@Test("Edits and deletions during webhook setup or POST preserve the source and undo any posted replay")
private func changesDuringReplay() async {
    enum ChangeAt { case discovery, post, delete }
    for (stage, replies, calls, result) in [
        (ChangeAt.discovery, [list([hook(9)])], ["list 30"], ReplayOutcome.sourceChanged(originalID: 700)),
        (.post, [list([hook(9)]), posted, Reply(204)], ["list 30", "post 9", "delete 31/800"], .sourceChanged(originalID: 700)),
        (.post, [list([hook(9)]), posted, denied, denied], ["list 30", "post 9", "delete 31/800", "rollback 9/800"], .cleanupFailed(originalID: 700, replayID: 800)),
        (.delete, [list([hook(9)])] + completed(), ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/700"], .replaced(messageID: 800)),
    ] {
        let recorder = RecordingDiscordClient(replies)
        let validity = ChangingReplaySource()
        let client = ObservedReplayClient(recorder: recorder) { request in
            switch (stage, request.endpoint) {
            case (.discovery, .api(.listChannelWebhooks)), (.post, .api(.executeWebhook)), (.delete, .api(.deleteMessage)):
                validity.change()
            default: break
            }
        }
        let delivery = DiscordReplay(client: client, botUserID: 100, log: { _ in })
        #expect(await delivery.deliver(source(isCurrent: validity.isCurrent), body: replayBody) == result)
        #expect(await recorder.calls.map(operation) == calls)
    }
}

@Test("An unobserved source edit, media change, deletion, or failed authoritative read prevents original deletion")
private func verifySourceVersion() async {
    let attachment: JSON = ["id": "123", "filename": "attachment.png", "size": 1, "url": "https://cdn.invalid/a", "proxy_url": "https://cdn.invalid/a"]
    let changes: [JSON] = [
        ["content": "changed"], ["edited_timestamp": "2026-02-12T10:01:00.123456+00:00"],
        ["attachments": [attachment]], ["sticker_items": [["id": "123", "name": "sticker", "format_type": 1]]],
        ["poll": [:]], ["message_reference": ["type": 1]], ["flags": 16384], ["type": 19],
        ["id": "701"], ["channel_id": "40"], ["webhook_id": "9"], ["author": ["id": "89", "username": "username", "discriminator": "0"]],
    ]
    let reads = changes.map { message(700, channel: 31, content: originalText, fields: $0) }
    for read in reads + [denied, unknownMessage, Reply.lostResponse, Reply(503), Reply(json: "{}")] {
        let (delivery, client, _) = adapter([list([hook(9)]), posted, read, Reply(204)])
        #expect(await delivery.deliver(source(), body: replayBody) == .sourceChanged(originalID: 700))
        #expect(await client.calls.map(operation) == ["list 30", "post 9", "get 31/700", "delete 31/800"])
    }
}

@Test("Originals survive when the channel-scoped replay read cannot confirm the complete replacement")
private func verifySurvivor() async {
    for thread in [true, false] {
        let channel = thread ? 31 : 30
        let start = [list([hook(9)]), post(channel: channel), message(700, channel: channel, content: originalText)]
        let operations = ["list 30", "post 9", "get \(channel)/700", "get \(channel)/800", "delete \(channel)/800"]
        let changes: [JSON] = [
            ["id": "801"], ["channel_id": "40"], ["webhook_id": "10"], ["content": "truncated"],
            ["author": ["id": "9", "username": "other", "discriminator": "0000", "avatar": "copied-avatar"]],
            ["author": ["id": "9", "username": "agent", "discriminator": "0000", "avatar": "different"]],
            ["author": ["id": "9", "username": "agent", "discriminator": "0000"]],
        ]
        let reads = changes.map { message(800, channel: channel, content: replayBody, hook: 9, fields: $0) }
        for read in reads + [denied, unknownMessage, Reply.lostResponse, Reply(503)] {
            let (delivery, client, _) = adapter(start + [read, unknownMessage])
            let source = source(channel: UInt64(channel), parent: thread ? 30 : nil)
            #expect(await delivery.deliver(source, body: replayBody) == .original(messageID: 700, reason: .rolledBack))
            #expect(await client.calls.map(operation) == operations)
        }
    }
}

@Test("A replay deleted during POST or final verification leaves the verified original as the survivor")
private func gatewayReplayDeletion() async {
    for duringPost in [true, false] {
        let validity = ChangingReplaySource()
        let reads = duringPost ? [message(700, channel: 31, content: originalText)] : verified()
        let recorder = RecordingDiscordClient([list([hook(9)]), posted] + reads + [unknownMessage])
        let client = ObservedReplayClient(recorder: recorder) { request in
            switch request.endpoint {
            case .api(.executeWebhook) where duringPost: validity.change()
            case let .api(.getMessage(_, id)) where !duringPost && id.rawValue == "800": validity.change()
            default: break
            }
        }
        let delivery = DiscordReplay(client: client, botUserID: 100, log: { _ in })
        let result = await delivery.deliver(source(replayIsPresent: { id in id != 800 || validity.isCurrent() }), body: replayBody)
        #expect(result == .original(messageID: 700, reason: .rolledBack))
        let operations = ["list 30", "post 9", "get 31/700"] + (duringPost ? [] : ["get 31/800"]) + ["delete 31/800"]
        #expect(await recorder.calls.map(operation) == operations)
    }
}

@Test("A missing replay does not establish that the original is unchanged")
private func missingReplayUnverifiedSource() async {
    for read in [message(700, channel: 31, content: "edited"), unknownMessage, denied, Reply.lostResponse] {
        let (delivery, client, _) = adapter([list([hook(9)]), posted, read, unknownMessage])
        let result = await delivery.deliver(source(replayIsPresent: { _ in false }), body: replayBody)
        #expect(result == .sourceChanged(originalID: 700))
        #expect(await client.calls.map(operation) == ["list 30", "post 9", "get 31/700", "delete 31/800"])
    }
}

@Test("Replay changes observed during a stale final read veto original deletion")
private func gatewayUpdateDuringVerification() async {
    let unwatched = ChangingReplaySource()
    let valid = ChangingReplaySource()
    let recorder = RecordingDiscordClient([list([hook(9)]), posted] + verified() + [Reply(204)])
    let client = ObservedReplayClient(recorder: recorder) { request in
        if case let .api(.getMessage(_, id)) = request.endpoint, id.rawValue == "800", !unwatched.isCurrent() {
            valid.change()
        }
    }
    let delivery = DiscordReplay(client: client, botUserID: 100, log: { _ in })
    let watched = source(watchReplay: { id, expectedBody in
        if id == 800 && expectedBody == replayBody { unwatched.change() }
    }, replayIsPresent: { _ in valid.isCurrent() })
    #expect(await delivery.deliver(watched, body: replayBody) == .original(messageID: 700, reason: .rolledBack))
    #expect(await recorder.calls.map(operation) == ["list 30", "post 9", "get 31/700", "get 31/800", "delete 31/800"])
}

@Test("Rate-limited replay writes leave the source intact and roll back any confirmed post with the ordinary client")
private func rateLimitedWrites() async {
    for duringPost in [true, false] {
        for limitedBeforeSend in [true, false] {
            let client = RecordingDiscordClient(duringPost ? [list([hook(9)])] : [list([hook(9)]), Reply(204)])
            let expectedWrites: [Reply] = duringPost ? [] : [posted] + verified()
            let writes = RecordingDiscordClient(expectedWrites + (limitedBeforeSend ? [] : [Reply(429)]))
            let writeClient = ObservedReplayClient(recorder: writes) { request in
                guard limitedBeforeSend else { return }
                switch (duringPost, request.endpoint) {
                case (true, .api(.executeWebhook)), (false, .api(.deleteMessage)):
                    throw DiscordHTTPError.rateLimited(url: "dummy-sensitive-url")
                default: break
                }
            }
            let log = ReplayLog()
            let replay = DiscordReplay(client: client, botUserID: 100, writeClient: writeClient, log: log.append)
            #expect(await replay.deliver(source(), body: replayBody) == .original(messageID: 700, reason: duringPost ? .postFailed : .rolledBack))
            #expect(await client.calls.map(operation) == (duringPost ? ["list 30"] : ["list 30", "delete 31/800"]))
            let attempted = duringPost ? ["post 9"] : ["post 9", "get 31/700", "get 31/800", "delete 31/700"]
            #expect(await writes.calls.map(operation) == (limitedBeforeSend ? Array(attempted.dropLast()) : attempted))
            #expect(!log.text.contains("dummy-sensitive-url"))
        }
    }
}
