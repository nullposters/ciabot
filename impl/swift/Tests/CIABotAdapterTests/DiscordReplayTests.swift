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
private func post(_ id: Int = 800, channel: Int = 31) -> Reply {
    Reply(json: #"{"id":"\#(id)","channel_id":"\#(channel)"}"#)
}
private let posted = post()
private let denied = Reply(403, json: #"{"code":50013,"message":"dummy-sensitive-upstream-error"}"#)
private let unknownMessage = Reply(404, json: #"{"code":10008,"message":"Unknown Message"}"#)
private let unknownWebhook = Reply(404, json: #"{"code":10015,"message":"Unknown Webhook"}"#)

private func source(
    channel: UInt64 = 31, parent: UInt64? = 30, message: UInt64 = 700,
    messages: Bool = true, webhooks: Bool = true, isCurrent: @escaping @Sendable () -> Bool = { true }
) -> ReplaySource {
    ReplaySource(channelID: channel, parentChannelID: parent, messageID: message, manageMessages: messages,
                 manageWebhooks: webhooks,
                 author: ReplayAuthor(username: "username", nickname: "agent", serverAvatarURL: "https://cdn.invalid/avatar.png",
                                     defaultAvatarURL: "https://cdn.invalid/default.png"), isCurrent: isCurrent)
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
    let (delivery, client, _) = adapter([list(hooks), posted, Reply(204), Reply(json: hook(5)), post(801, channel: 32), Reply(204)])
    #expect(await delivery.deliver(source(), body: replayBody) == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(channel: 32, message: 701), body: "second") == .replaced(messageID: 801))
    let calls = await client.calls
    try #require(calls.map(operation) == ["list 30", "post 5", "delete 31/700", "check 5", "post 5", "delete 32/701"])
    let message = try calls[1].json(as: JSON.self)
    #expect(message["content"] as? String == replayBody)
    #expect(message["username"] as? String == "agent")
    #expect(message["avatar_url"] as? String == "https://cdn.invalid/avatar.png")
    let mentions = try #require(message["allowed_mentions"] as? JSON)
    #expect(mentions["parse"] as? [String] == [])
    #expect(mentions["replied_user"] as? Bool == false)
    #expect(mentions["roles"] == nil && mentions["users"] == nil)
    #expect(query("wait", calls[1]) == "true" && query("thread_id", calls[1]) == "31")
    #expect(query("thread_id", calls[4]) == "32")
    #expect(usesCredential(calls[1], dummyToken) && usesCredential(calls[4], dummyToken))
}

@Test("An ordinary channel creates its own CIABot webhook and executes without a thread")
private func replayChannelCreates() async throws {
    let (delivery, client, _) = adapter([list([]), Reply(json: hook(8, channel: 40)), post(channel: 40), Reply(204)])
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
        denied, list([hook(5)]), posted, Reply(204), list([hook(6, channel: 40)]), post(801, channel: 41), Reply(204),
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
    let (delivery, client, _) = adapter([list([hook(9)]), posted, unknownMessage, Reply(204)])
    #expect(await delivery.deliver(source(), body: replayBody) == .sourceChanged(originalID: 700))
    #expect(await client.calls.map(operation) == ["list 30", "post 9", "delete 31/700", "rollback 9/800"])
}

@Test("A lost post or delete response stops before another write could duplicate or lose the message")
private func replayAmbiguousResponses() async {
    for response in [Reply.lostResponse, Reply(204), Reply(json: #"{"id":"0"}"#), Reply(json: #"{"id":"800"}"#), Reply(502)] {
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

@Test("Concurrent messages share one webhook setup and post independently")
private func replayConcurrentSetup() async {
    // Either call can start after the first setup finishes and recheck the cache. Use a response
    // with the required fields for both GET and POST, regardless of task scheduling.
    let responses = Array(repeating: Reply(json: hook(800)), count: 6)
    let (delivery, client, _) = adapter([list([])] + responses)
    async let first = delivery.deliver(source(channel: 30, parent: nil, message: 700), body: "first")
    async let second = delivery.deliver(source(channel: 30, parent: nil, message: 701), body: "second")
    let outcomes = await [first, second]
    #expect(outcomes == [.replaced(messageID: 800), .replaced(messageID: 800)])
    let operations = await client.calls.map(operation)
    #expect(operations.filter { $0 != "check 800" }.sorted() == ["list 30", "create 30", "post 800", "post 800", "delete 30/700", "delete 30/701"].sorted())
}

@Test("A moved or inaccessible cached webhook is rediscovered before sending another message's content")
private func revalidateMovedWebhook() async {
    for moved in [Reply(json: hook(9, channel: 40)), unknownWebhook, denied] {
        let (delivery, client, _) = adapter([
            list([hook(9)]), posted, Reply(204), moved, list([hook(10)]), post(801), Reply(204),
        ])
        #expect(await delivery.deliver(source(), body: "first") == .replaced(messageID: 800))
        #expect(await delivery.deliver(source(message: 701), body: "second") == .replaced(messageID: 801))
        #expect(await client.calls.map(operation) == [
            "list 30", "post 9", "delete 31/700", "check 9", "list 30", "post 10", "delete 31/701",
        ])
    }
    let (delivery, client, _) = adapter([list([hook(9)]), posted, Reply(204), Reply(503)])
    #expect(await delivery.deliver(source(), body: "first") == .replaced(messageID: 800))
    #expect(await delivery.deliver(source(message: 701), body: "second") == .original(messageID: 701, reason: .postFailed))
    #expect(await client.calls.map(operation) == ["list 30", "post 9", "delete 31/700", "check 9"])
}

@Test("A misplaced copy is removed with bot or webhook credentials, and inconclusive cleanup preserves the original")
private func misplacedPost() async {
    for (cleanup, outcome) in [
        ([Reply(204)], ReplayOutcome.original(messageID: 700, reason: .rolledBack)),
        ([denied, Reply(204)], .original(messageID: 700, reason: .rolledBack)),
        ([denied, unknownMessage, Reply(204)], .original(messageID: 700, reason: .rolledBack)),
        ([denied, denied, denied], .cleanupFailed(originalID: 700, replayID: 800)),
        ([Reply.lostResponse, unknownMessage, unknownMessage], .cleanupFailed(originalID: 700, replayID: 800)),
    ] {
        let (delivery, client, log) = adapter([list([hook(9)]), post(channel: 40)] + cleanup + [list([hook(10)]), post(801), Reply(204)])
        #expect(await delivery.deliver(source(), body: replayBody) == outcome)
        #expect(await delivery.deliver(source(message: 701), body: "next") == .replaced(messageID: 801))
        let calls = await client.calls
        let webhookDeletes = calls.filter { operation($0) == "rollback 9/800" }
        #expect(calls.map(operation) == ["list 30", "post 9", "delete 40/800"] +
                Array(repeating: "rollback 9/800", count: cleanup.count - 1) + ["list 30", "post 10", "delete 31/701"])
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
        (.post, [list([hook(9)]), posted, Reply(204)], ["list 30", "post 9", "rollback 9/800"], .sourceChanged(originalID: 700)),
        (.post, [list([hook(9)]), posted, denied], ["list 30", "post 9", "rollback 9/800"], .cleanupFailed(originalID: 700, replayID: 800)),
        (.delete, [list([hook(9)]), posted, Reply(204)], ["list 30", "post 9", "delete 31/700"], .replaced(messageID: 800)),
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

@Test("Rate-limited replay writes leave the source intact and roll back any confirmed post with the ordinary client")
private func rateLimitedWrites() async {
    for duringPost in [true, false] {
        for limitedBeforeSend in [true, false] {
            let client = RecordingDiscordClient(duringPost ? [list([hook(9)])] : [list([hook(9)]), Reply(204)])
            let expectedWrites: [Reply] = duringPost ? [] : [posted]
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
            #expect(await client.calls.map(operation) == (duringPost ? ["list 30"] : ["list 30", "rollback 9/800"]))
            let attempted = duringPost ? ["post 9"] : ["post 9", "delete 31/700"]
            #expect(await writes.calls.map(operation) == (limitedBeforeSend ? Array(attempted.dropLast()) : attempted))
            #expect(!log.text.contains("dummy-sensitive-url"))
        }
    }
}
