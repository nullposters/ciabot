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
private let posted = Reply(json: #"{"id":"800"}"#)
private let denied = Reply(403, json: #"{"code":50013,"message":"dummy-sensitive-upstream-error"}"#)
private let unknownMessage = Reply(404, json: #"{"code":10008,"message":"Unknown Message"}"#)
private let unknownWebhook = Reply(404, json: #"{"code":10015,"message":"Unknown Webhook"}"#)

private func source(
    channel: UInt64 = 31, parent: UInt64? = 30, message: UInt64 = 700,
    messages: Bool = true, webhooks: Bool = true
) -> ReplaySource {
    ReplaySource(channelID: channel, parentChannelID: parent, messageID: message, manageMessages: messages,
                 manageWebhooks: webhooks,
                 author: ReplayAuthor(username: "username", nickname: "agent", serverAvatarURL: "https://cdn.invalid/avatar.png",
                                     defaultAvatarURL: "https://cdn.invalid/default.png"))
}

private func hook(_ id: Int, name: String = "CIABot", owner: Int = 100, type: Int = 1, token: String = dummyToken) -> String {
    #"{"id":"\#(id)","type":\#(type),"name":"\#(name)","user":{"id":"\#(owner)","username":"bot","discriminator":"0"},"token":"\#(token)"}"#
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
    case let .api(.executeWebhook(id, _)): return "post \(id.rawValue)"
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
    let (delivery, client, _) = adapter([list(hooks), posted, Reply(204), Reply(json: #"{"id":"801"}"#), Reply(204)])
    #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(channel: 32, message: 701), body: "second") == .replaced(messageID: 801))
    let calls = await client.calls
    try #require(calls.map(operation) == ["list 30", "post 5", "delete 31/700", "post 5", "delete 32/701"])
    let message = try calls[1].json(as: JSON.self)
    #expect(message["content"] as? String == replayBody)
    #expect(message["username"] as? String == "agent")
    #expect(message["avatar_url"] as? String == "https://cdn.invalid/avatar.png")
    let mentions = try #require(message["allowed_mentions"] as? JSON)
    #expect(mentions["parse"] as? [String] == [])
    #expect(mentions["replied_user"] as? Bool == false)
    #expect(mentions["roles"] == nil && mentions["users"] == nil)
    #expect(query("wait", calls[1]) == "true" && query("thread_id", calls[1]) == "31")
    #expect(query("thread_id", calls[3]) == "32")
    #expect(usesCredential(calls[1], dummyToken) && usesCredential(calls[3], dummyToken))
}

@Test("An ordinary channel creates its own CIABot webhook and executes without a thread")
private func replayChannelCreates() async throws {
    let (delivery, client, _) = adapter([list([]), Reply(json: hook(8)), posted, Reply(204)])
    #expect(await delivery.deliver(source(channel: 40, parent: nil), body: replayBody) == .replaced(messageID: 800))
    let calls = await client.calls
    try #require(calls.map(operation) == ["list 40", "create 40", "post 8", "delete 40/700"])
    #expect(try calls[1].json(as: JSON.self)["name"] as? String == "CIABot")
    #expect(query("thread_id", calls[2]) == nil)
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
    ] {
        let (delivery, client, log) = adapter(responses)
        #expect(await delivery.deliver(source(), body: replayBody) == .original(messageID: 700, reason: .postFailed))
        #expect(await client.calls.map(operation) == expected)
        #expect(log.text.contains(stage))
        #expect(!log.text.contains(dummyToken) && !log.text.contains("dummy-sensitive-upstream-error"))
    }
}

@Test("A stale webhook is forgotten and the post is retried once with a new address")
private func replayStaleHook() async throws {
    for gone in [unknownWebhook, Reply(401, json: #"{"code":50027,"message":"Invalid Webhook Token"}"#)] {
        let (delivery, client, _) = adapter([
            list([hook(5)]), gone, list([hook(5)]), Reply(json: hook(6, token: "new-dummy")), posted, Reply(204),
        ])
        #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
        let calls = await client.calls
        try #require(calls.map(operation) == ["list 30", "post 5", "list 30", "create 30", "post 6", "delete 31/700"])
        #expect(usesCredential(calls[1], dummyToken) && usesCredential(calls[4], "new-dummy"))
    }
    let (delivery, client, _) = adapter([list([hook(5)]), unknownWebhook, list([hook(6)]), unknownWebhook])
    #expect(await delivery.deliver(source(), body: replayBody) == .original(messageID: 700, reason: .postFailed))
    #expect(await client.calls.map(operation) == ["list 30", "post 5", "list 30", "post 6"])
}

@Test("Failed webhook discovery can recover on a later message and caches stay local to each parent")
private func replayDiscoveryRecovery() async {
    let (delivery, client, _) = adapter([
        denied, list([hook(5)]), posted, Reply(204), list([hook(6)]), Reply(json: #"{"id":"801"}"#), Reply(204),
    ])
    #expect(await delivery.deliver(source(), body: replayBody) == .original(messageID: 700, reason: .postFailed))
    #expect(await delivery.deliver(source(message: 701), body: "later") == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(channel: 41, parent: 40, message: 702), body: "other") == .replaced(messageID: 801))
    #expect(await client.calls.map(operation) == [
        "list 30", "list 30", "post 5", "delete 31/701", "list 40", "post 6", "delete 41/702",
    ])
}

@Test("Original deletion failure takes down the replay in its thread and reports both IDs if rollback fails")
private func replayRollback() async throws {
    for (rollback, expected) in [
        (Reply(204), ReplayOutcome.original(messageID: 700, reason: .rolledBack)),
        (unknownMessage, .original(messageID: 700, reason: .rolledBack)),
        (denied, .cleanupFailed(originalID: 700, replayID: 800)),
        (Reply.lostResponse, .cleanupFailed(originalID: 700, replayID: 800)),
    ] {
        let (delivery, client, log) = adapter([list([hook(9)]), posted, denied, rollback])
        #expect(await delivery.deliver(source(), body: replayBody) == expected)
        let calls = await client.calls
        try #require(calls.map(operation) == ["list 30", "post 9", "delete 31/700", "rollback 9/800"])
        #expect(query("thread_id", calls[3]) == "31")
        #expect(usesCredential(calls[3], dummyToken))
        #expect(log.text.contains("700") && log.text.contains("800"))
        #expect(!log.text.contains(dummyToken) && !log.text.contains("dummy-sensitive-upstream-error"))
    }
    let (delivery, client, _) = adapter([list([hook(9)]), posted, unknownMessage])
    #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
    #expect(await client.calls.map(operation) == ["list 30", "post 9", "delete 31/700"])
}

@Test("A lost post or delete response stops before another write could duplicate or lose the message")
private func replayAmbiguousResponses() async {
    for response in [Reply.lostResponse, Reply(204), Reply(json: #"{"id":"0"}"#), Reply(502)] {
        let (delivery, client, _) = adapter([list([hook(9)]), response])
        #expect(await delivery.deliver(source(), body: replayBody) == .unconfirmedPost(originalID: 700))
        #expect(await client.calls.map(operation) == ["list 30", "post 9"])
    }
    for response in [Reply.lostResponse, Reply(504)] {
        let (delivery, client, _) = adapter([list([hook(9)]), posted, response])
        #expect(await delivery.deliver(source(), body: replayBody) == .unconfirmedDelete(originalID: 700, replayID: 800))
        #expect(await client.calls.map(operation) == ["list 30", "post 9", "delete 31/700"])
    }
}

@Test("Concurrent sibling thread replays share one webhook lookup and creation")
private func replayConcurrentSetup() async {
    // The two posts and two deletes may interleave. Delete endpoints ignore the response body.
    let responses = (800...803).map { Reply(json: #"{"id":"\#($0)"}"#) }
    let (delivery, client, _) = adapter([list([]), Reply(json: hook(1))] + responses)
    async let first = delivery.deliver(source(channel: 31, message: 700), body: "first")
    async let second = delivery.deliver(source(channel: 32, message: 701), body: "second")
    let outcomes = await [first, second]
    let ids = outcomes.compactMap { outcome -> UInt64? in
        if case let .replaced(id) = outcome { return id }
        return nil
    }
    #expect(Set(ids).count == 2)
    let operations = await client.calls.map(operation)
    #expect(operations.sorted() == ["list 30", "create 30", "post 1", "post 1", "delete 31/700", "delete 32/701"].sorted())
}
