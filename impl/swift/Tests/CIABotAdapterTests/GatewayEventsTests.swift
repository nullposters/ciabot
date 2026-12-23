@testable import CIABotCore
import DiscordBM
import Foundation
import Logging
import Testing

@testable import CIABot

private typealias JSON = [String: Any]

private struct UnexpectedVideoFetch: VideoFetcher {
    func fetch(_ url: String, limit: Int) async throws -> Video {
        Issue.record("A queued original that was edited or deleted attempted a video fetch.")
        throw URLError(.cancelled)
    }
}

private actor BlockedVideos: VideoFetcher {
    private(set) var urls: [String] = []
    private var released = false
    private var waiting: [CheckedContinuation<Void, Never>] = []

    func fetch(_ url: String, limit: Int) async throws -> Video {
        urls.append(url)
        if !released { await withCheckedContinuation { waiting.append($0) } }
        return Video(bytes: Data([1, 2, 3]))
    }

    func release() {
        released = true
        for wait in waiting { wait.resume() }
        waiting.removeAll()
    }
}

@Test("Blocked video jobs leave the gateway responsive and use links at capacity")
private func gatewayBoundedVideos() async throws {
    let config = try StartupSettings(environment: ["DISCORD_TOKEN":"dummy", "CIABOT_DB":":memory:", "CIABOT_DEV_GUILD_ID":"42"])
    let store = try await GuildStore.open(settings: config)
    let client = RecordingDiscordClient(Array(repeating: .init(), count: 6))
    let commands = DiscordCommands(client: client, settings: config, store: store)
    let fetcher = BlockedVideos()
    let diagnostic: @Sendable (String) -> Void = { Issue.record("\($0)") }
    let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
                                              fetcher: fetcher, diagnostic: diagnostic)
    let (events, input) = AsyncStream<Gateway.Event>.makeStream()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands, diagnostic: diagnostic) {
        event, settings, policy in
        await pipeline.handle(event, settings: settings, eligibility: policy)
        if event.messageID == 5 {
            #expect(await fetcher.urls.count == 2)
            #expect(await client.calls.count == 4)
            await fetcher.release()
        }
    }
    do {
        let allow = String(StringBitField<Permission>([.attachFiles, .embedLinks, .manageMessages]).rawValue)
        for id in 42...44 {
            let channel: JSON = ["id": String(id+10), "type": 0, "permission_overwrites": [
                ["id": String(id), "type": 0, "allow": allow, "deny": "0"]
            ]]
            try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild(String(id), channels: [channel]))))
            try await store.updateSettings(for: UInt64(id)) {
                $0.embedsMode = .reply
                $0.enabled = false
                $0.talliesEnabled = false
            }
        }
        func original(_ id: Int, _ guild: Int) throws -> Gateway.Event {
            let content = id == 5 ? "done" : "https://instagram.com/p/\(id)"
            return try .init(opcode: .dispatch, data: .messageCreate(decode(Gateway.MessageCreate.self,
                message(["id": String(id), "guild_id": String(guild), "channel_id": String(guild+10), "content": content]))))
        }
        let first = try original(1, 42), second = try original(2, 43)
        let rest: [Gateway.Event] = try [
            original(3, 42), original(4, 44),
            .init(opcode: .dispatch, data: .messageDelete(decode(Gateway.MessageDelete.self, [
                "id":"1", "channel_id":"52", "guild_id":"42"
            ]))),
            original(5, 44)
        ]
        let driver = Task {
            let deadline = ContinuousClock.now + .seconds(8)
            for (offset, event) in [first, second].enumerated() {
                input.yield(event)
                while await fetcher.urls.count <= offset && ContinuousClock.now < deadline {
                    try? await Task.sleep(for: .milliseconds(5))
                }
            }
            for event in rest { input.yield(event) }
            while await client.calls.count < 6 && ContinuousClock.now < deadline {
                try? await Task.sleep(for: .milliseconds(5))
            }
            if ContinuousClock.now >= deadline { Issue.record("Video requests blocked the gateway") }
            await fetcher.release()
            input.finish()
        }
        try await gateway.run(events)
        await driver.value
        let calls = await client.calls
        try #require(calls.count == 6)
        #expect(await fetcher.urls == ["https://instagram.com/p/1", "https://instagram.com/p/2"])
        let payloads = try calls.map { try $0.json(as: JSON.self) }
        #expect(payloads.compactMap { ($0["message_reference"] as? JSON)?["message_id"] as? String } == ["3", "4", "2"])
        #expect(payloads.compactMap { $0["content"] as? String } == ["https://kkinstagram.com/p/3", "https://kkinstagram.com/p/4"])
        #expect(calls.map { $0.files.count } == [0, 0, 0, 0, 1, 0])
        for index in [1, 3, 5] { #expect(payloads[index]["flags"] as? Int == 4) }
        try await store.close()
    } catch {
        input.finish()
        await fetcher.release()
        try? await store.close()
        throw error
    }
}

private final class RecordedScoring: @unchecked Sendable {
    private let lock = NSLock()
    private var inputs: [String] = []
    func score(_ text: String, examples: [String]) -> [Double] {
        lock.withLock { inputs.append(text) }
        return examples.map { _ in 0.5 }
    }
    var texts: [String] { lock.withLock { inputs } }
}

@Test("Queued edits and deletes respect the original thread parent, author and scope", arguments: [ChannelsCover.redaction, .everything])
private func queuedThreadPolicy(scope: ChannelsCover) async throws {
    let config = try StartupSettings(environment: ["DISCORD_TOKEN":"dummy","CIABOT_DB":":memory:","CIABOT_DEV_GUILD_ID":"42"])
    let store = try await GuildStore.open(settings: config)
    let client = RecordingDiscordClient()
    let commands = DiscordCommands(client: client, settings: config, store: store)
    let scores = RecordedScoring()
    let diagnostics: @Sendable (String) -> Void = { Issue.record("\($0)") }
    let pipeline = MessagePipeline(store: store, effects: DiscordMessageEffects(client: client, diagnostic: diagnostics),
        replay: { source, _ in Issue.record("Stale source was replayed"); return .sourceChanged(originalID: source.messageID) },
        diagnostic: diagnostics, fetcher: UnexpectedVideoFetch(), topicModel: TopicScoring(state: { .ready }, similarities: scores.score),
        draw: { _ in Issue.record("Unexpected random draw"); return 0 })
    let (entered, started) = AsyncStream<Void>.makeStream()
    let (released, release) = AsyncStream<Void>.makeStream()
    let (drained, drain) = AsyncStream<Void>.makeStream()
    let received = ReceivedMessages()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands, diagnostic: diagnostics) { event, settings, policy in
        if event.messageID == 1 {
            started.finish()
            for await _ in released {}
        } else if event.messageID == 99 {
            drain.finish()
        } else {
            #expect(!event.isCurrent())
            await received.receive(event, settings, policy)
            await pipeline.handle(event, settings: settings, eligibility: policy)
        }
    }
    let deadline = Task {
        do { try await Task.sleep(for: .seconds(10)) } catch { return }
        Issue.record("Timed out waiting for queued thread policy")
        started.finish()
        release.finish()
        drain.finish()
    }
    defer { deadline.cancel() }
    do {
        let parent: [JSON] = [["id":"10","type":0], ["id":"20","type":0], ["id":"90","type":0]]
        let threads: [JSON] = [["id":"50","type":11,"parent_id":"10"], ["id":"51","type":11,"parent_id":"20"]]
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild(channels: parent, threads: threads))))
        try await store.updateSettings(for: 42) {
            $0.channelsCover = scope
            $0.channelMode = .deny
            $0.channels = [10]
            $0.dossiersEnabled = true
            $0.baseChance = 100
            $0.maxChance = 100
            $0.words = [MatchTerm(text: "original")]
        }
        let now = Date(timeIntervalSince1970: 1767323045)
        _ = try await store.enlist(for: 42, user: 4194304, at: now) { _ in true }
        try await store.createTally(TallyDefinition(name:"original", words:[MatchTerm(text:"original")], reaction:"📁"), for:42)
        func create(_ id: String, _ channel: String, _ text: String) throws -> Gateway.Event.Payload {
            .messageCreate(try decode(Gateway.MessageCreate.self, message(["id":id,"channel_id":channel,"content":text,"member":["roles":[]]])))
        }
        let batch: [Gateway.Event.Payload] = try [
            create("1","90","start"), create("2","50","original denied https://instagram.com/p/denied"),
            create("3","51","original allowed https://instagram.com/p/allowed"),
            .messageUpdate(decode(DiscordChannel.PartialMessage.self, ["id":"2","channel_id":"50","content":"changed"])),
            .messageDelete(decode(Gateway.MessageDelete.self, ["id":"3","channel_id":"51","guild_id":"42"])),
            create("99","90","finish"),
        ]
        let inputs = PendingInputs(batch, entered: entered, release: release, drained: drained)
        try await gateway.run(AsyncStream(unfolding: { await inputs.next() }))
        let expectedIDs: [UInt64] = scope == .redaction ? [2,3] : [3]
        let observed = await received.entries
        #expect(observed.map { $0.0.messageID } == expectedIDs)
        #expect(observed.map { $0.0.parentID } == (scope == .redaction ? [10,20] : [20]))
        #expect(observed.allSatisfy { $0.0.authorID == 4194304 })
        let board = try await store.leaderboard("original", for:42)
        #expect(board.entries.map(\.userID) == [4194304] && board.entries.first?.count == UInt64(expectedIDs.count))
        let snapshot = try #require(try await store.dossier(for:42, user:4194304, now:now))
        let totals = try #require(snapshot.days.values.first)
        #expect(totals.channels == (scope == .redaction ? ["10":1,"20":1] : ["20":1]))
        #expect(totals.scored == expectedIDs.count && scores.texts.count == expectedIDs.count)
        #expect(!scores.texts.contains("changed") && scores.texts.contains(where: { $0.contains("original allowed") }))
        #expect(await client.calls.isEmpty)
        try await store.close()
    } catch { try? await store.close(); throw error }
}

@Test("A denied thread under redaction-only scope keeps independent effects after role resolution")
private func redactionScopeAndAuthorRoles() async throws {
    let config = try StartupSettings(environment: ["DISCORD_TOKEN":"dummy","CIABOT_DB":":memory:","CIABOT_DEV_GUILD_ID":"42"])
    let store = try await GuildStore.open(settings: config)
    let client = RecordingDiscordClient([.init(204), .init(json: #"{"roles":[]}"#), .init(204), .init(204), .init(503), .init(204)])
    let commands = DiscordCommands(client: client, settings: config, store: store)
    let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100) { Issue.record("\($0)") }
    let received = ReceivedMessages()
    await confirmation("Only the failed original-author role lookup logs a diagnostic", expectedCount: 1) { logged in
        let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands, diagnostic: { detail in
            #expect(detail.contains("resolve author roles") && detail.contains("42"))
            logged()
        }) { event, settings, policy in
            await received.receive(event, settings, policy)
            await pipeline.handle(event, settings: settings, eligibility: policy)
        }
        do {
            var server = guild(channels: [["id":"10","type":0]], threads: [["id":"50","type":11,"parent_id":"10"]])
            server["owner_id"] = "100"
            try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, server)))
            try await store.updateSettings(for: 42) {
                $0.channelsCover = .redaction
                $0.channelMode = .deny
                $0.channels = [10]
                $0.baseChance = 100
                $0.maxChance = 100
                $0.words = [MatchTerm(text:"term")]
                $0.exclusions = [Exclusion(target:.role(77), features:[.tallies])]
                $0.reactions = [try UserReactionRule(userID:4194304, reaction:"🔥", chance:100)]
            }
            try await store.createTally(TallyDefinition(name:"term", words:[MatchTerm(text:"term")], reaction:"🍵"), for:42)
            for (id, member): (Int, JSON) in [(2, ["roles":["77"]]), (3, ["nick":"unresolved"]), (4, [:])] {
                try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(["id":String(id),"member":member,"content":"term"]))))
            }
            let entries = await received.entries
            #expect(entries.map { $0.1.canTally } == [false,true,false])
            #expect(entries.allSatisfy { !$0.1.canRedact && $0.1.canReact && $0.0.parentID == 10 && $0.0.authorID == 4194304 })
            let saved = try await store.leaderboard("term", for:42)
            #expect(saved.entries.count == 1 && saved.entries.first?.userID == 4194304 && saved.entries.first?.count == 1)
            let calls = await client.calls
            try #require(calls.count == 6)
            for index in [1,4] {
                guard case let .api(.getGuildMember(guild, user)) = calls[index].request.endpoint else {
                    Issue.record("Expected an original-author member lookup")
                    return
                }
                #expect(guild.rawValue == "42" && user.rawValue == "4194304")
            }
            for (index, message, value) in [(0,"2","🔥"),(2,"3","🍵"),(3,"3","🔥"),(5,"4","🔥")] {
                guard case let .api(.addMessageReaction(channel, target, emoji)) = calls[index].request.endpoint else {
                    Issue.record("Expected a reaction on the surviving original")
                    return
                }
                #expect(channel.rawValue == "50" && target.rawValue == message && emoji == value)
            }
        } catch { Issue.record(error) }
    }
    try await store.close()
}

private let timestamp = "2026-01-02T03:04:05.000000+00:00"
private var bot: JSON { ["id": "100", "username": "bot", "discriminator": "0", "bot": true] }
private var author: JSON {
    ["id": "4194304", "username": "example", "discriminator": "0", "global_name": "Display", "avatar": "userhash"]
}

private func decode<T: Decodable>(_ type: T.Type, _ object: JSON) throws -> T {
    try JSONDecoder().decode(type, from: JSONSerialization.data(withJSONObject: object))
}

private actor ReceivedMessages {
    var entries: [(GatewayMessage, MessageEligibility)] = []
    var currentIDs: [UInt64] = []
    func receive(_ message: GatewayMessage, _ settings: GuildSettings, _ eligibility: MessageEligibility) async {
        entries.append((message, eligibility))
        if message.isCurrent() { currentIDs.append(message.messageID) }
    }
}

private func message(_ changes: JSON = [:]) -> JSON {
    var result: JSON = [
        "id": "60", "guild_id": "42", "channel_id": "50", "author": author, "content": "js",
        "timestamp": timestamp, "type": 0, "tts": false, "mention_everyone": false,
        "mention_roles": [], "mentions": [], "attachments": [], "embeds": [], "pinned": false,
        "member": ["nick": "Nickname", "avatar": "a_serverhash"],
    ]
    result.merge(changes) { _, new in new }
    return result
}

private func guild(_ id: String = "42", channels: [JSON] = [], threads: [JSON] = []) -> JSON {
    let everyone: JSON = [
        "id": id, "name": "@everyone", "permissions": String(StringBitField<Permission>([.viewChannel, .sendMessages]).rawValue),
        "color": 0, "colors": ["primary_color": 0], "hoist": false, "position": 0, "managed": false,
        "mentionable": false, "flags": 0,
    ]
    return [
        "id": id, "name": "example", "owner_id": "111", "afk_timeout": 60, "verification_level": 0,
        "default_message_notifications": 0, "explicit_content_filter": 0, "roles": [everyone], "emojis": [],
        "features": [], "mfa_level": 0, "system_channel_flags": 0, "premium_tier": 0, "preferred_locale": "en-US",
        "nsfw_level": 0, "premium_progress_bar_enabled": false, "nsfw": false, "joined_at": timestamp, "large": false,
        "member_count": 1, "voice_states": [], "members": [["user": bot, "roles": ["9"]]], "channels": channels,
        "threads": threads, "presences": [], "stage_instances": [], "guild_scheduled_events": [],
    ]
}

private func withGateway(
    onMessage: GatewayEvents.Handler? = nil,
    _ body: (GatewayEvents, ReceivedMessages, GuildStore, RecordingDiscordClient) async throws -> Void
) async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "42",
    ])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient()
    let commands = DiscordCommands(client: client, settings: settings, store: store)
    let messages = ReceivedMessages()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands,
                               diagnostic: { Issue.record("\($0)") }, messageHandler: onMessage ?? { await messages.receive($0, $1, $2) })
    do { try await body(gateway, messages, store, client) }
    catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

@Test("Ready and join seed defaults once, ignored gateway events never reach delivery or make requests")
private func routeGatewayEvents() async throws {
    try await withGateway { gateway, messages, store, client in
        let ready = try decode(Gateway.Ready.self, [
            "v": 10, "user": bot, "guilds": [["id": "42"]], "session_id": "session", "application": ["id": "100"],
        ])
        try await gateway.handle(.ready(ready))
        #expect(try await store.tallies(for: 42).all.count == 1)
        try await store.deleteTally("js", for: 42)
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild())))
        #expect(try await store.tallies(for: 42).all.isEmpty)
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild("77"))))
        #expect(try await store.tallies(for: 77).all.count == 1)

        let skipped: [JSON] = [
            ["guild_id": NSNull()], ["author": bot], ["webhook_id": "88"], ["type": 6],
            ["message_reference": ["type": 1, "message_id": "77"]], ["flags": 1 << 14], ["content": ">>js"],
        ]
        for changes in skipped {
            try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(changes))))
        }
        try await gateway.handle(.messageUpdate(decode(DiscordChannel.PartialMessage.self, [
            "channel_id": "50", "id": "60", "guild_id": "42", "content": "js",
        ])))
        #expect(await messages.entries.isEmpty)
        #expect(await client.calls.isEmpty)
    }
}

@Test("A thread inherits parent overwrites, routes webhook and send permissions separately, and preserves original identity")
private func threadPermissions() async throws {
    try await withGateway { gateway, messages, _, client in
        let parent: JSON = [
            "id": "10", "type": 15, "permission_overwrites": [
                ["id": "42", "type": 0, "allow": "0", "deny": String(StringBitField<Permission>([.sendMessages]).rawValue)],
                ["id": "9", "type": 0, "allow": String(StringBitField<Permission>([.manageMessages, .sendMessagesInThreads, .embedLinks]).rawValue), "deny": "0"],
                ["id": "100", "type": 1, "allow": "0", "deny": String(StringBitField<Permission>([.manageMessages]).rawValue)],
            ],
        ]
        let thread: JSON = ["id": "50", "type": 11, "parent_id": "10"]
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild(channels: [parent], threads: [thread]))))
        let reference: JSON = ["type": 0, "message_id": "101", "channel_id": "10", "guild_id": "42"]
        try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message([
            "type": 19, "message_reference": reference, "referenced_message": message(), "flags": 4, "edited_timestamp": timestamp,
        ]))))
        let (event, eligibility) = try #require(await messages.entries.first)
        #expect(event.guildID == 42 && event.channelID == 50 && event.parentID == 10 && event.authorID == 4194304)
        #expect(event.content == "js" && event.messageID == 60 && event.flags == 4 && event.timestamp.timeIntervalSince1970 == 1767323045)
        #expect(event.editedAt == event.timestamp && event.isReply)
        #expect(event.username == "example" && event.displayName == "Display" && event.nickname == "Nickname")
        #expect(event.serverAvatarURL == "https://cdn.discordapp.com/guilds/42/users/4194304/avatars/a_serverhash.gif")
        #expect(event.userAvatarURL == "https://cdn.discordapp.com/avatars/4194304/userhash.png")
        #expect(event.defaultAvatarURL == "https://cdn.discordapp.com/embed/avatars/1.png")
        #expect(ReplayText.format("body", replyingTo: event.reply) == .body("> ↪ Replying to <@4194304>: https://discord.com/channels/42/10/101\nbody"))
        #expect(event.permissions == .init(viewChannel: true, sendMessagesInThreads: true, embedLinks: true))
        #expect(eligibility.canRedact)
        #expect(await client.calls.isEmpty)
    }
}

@Test("Attachments, stickers, polls and forum or media starters reach other effects with replacement disabled")
private func contentGates() async throws {
    try await withGateway { gateway, messages, _, client in
        let channels: [JSON] = [
            ["id": "10", "type": 15], ["id": "11", "type": 16], ["id": "12", "type": 0, "parent_id": "99"],
        ]
        let threads: [JSON] = [["id": "50", "type": 11, "parent_id": "10"], ["id": "51", "type": 11, "parent_id": "11"]]
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild(channels: channels, threads: threads))))
        let cases: [JSON] = [
            ["attachments": [["id": "2", "filename": "a", "size": 1, "url": "https://example.org/a", "proxy_url": "https://example.org/a"]]],
            ["sticker_items": [["id": "2", "name": "sticker", "format_type": 1]]],
            ["poll": ["question": ["text": "?"], "answers": [], "allow_multiselect": false, "layout_type": 1]],
            ["id": "50"], ["channel_id": "51", "id": "51"], ["channel_id": "12", "id": "12"],
        ]
        for changes in cases {
            try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(changes))))
        }
        let entries = await messages.entries
        #expect(entries.map { $0.0.canReplace } == [false, false, false, false, false, true])
        #expect(entries.map { $0.1.canRedact } == [false, false, false, false, false, true])
        #expect(entries.last?.0.parentID == nil)
        #expect(await client.calls.isEmpty)
    }
}

@Test("Administrator bypasses overwrites and losing View Channel removes all effective permissions")
private func adminAndVisibility() throws {
    let deny = try decode(DiscordChannel.Overwrite.self, ["id": "100", "type": 1, "deny": "1024", "allow": "0"])
    let perms: StringBitField<Permission> = [.viewChannel, .manageMessages, .manageWebhooks, .sendMessages, .embedLinks]
    let hidden = GatewayEvents.permissions(guild: "42", owner: "111", bot: "100", botRoles: ["9"],
                                          roles: ["42": perms], overwrites: [deny])
    #expect(hidden == .init())
    let admin = GatewayEvents.permissions(guild: "42", owner: "111", bot: "100", botRoles: ["9"],
                                         roles: ["42": perms, "9": [.administrator]], overwrites: [deny])
    #expect(admin == .init(viewChannel: true, manageMessages: true, manageWebhooks: true, sendMessages: true,
                           sendMessagesInThreads: true, embedLinks: true, addReactions: true, attachFiles: true))
}

@Test("A queued dossier read cannot delay an edit or another guild's command acknowledgement",
      arguments: ["export", "status", "list"])
private func interactionsDuringDatabaseWait(command: String) async throws {
    let settings = try StartupSettings(environment: ["DISCORD_TOKEN":"dummy", "CIABOT_DB":":memory:",
                                                    "CIABOT_COMMAND_NAME":"fbi", "CIABOT_DEV_GUILD_ID":"42"])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient([.init(204), .init()])
    let commands = DiscordCommands(client: client, settings: settings, store: store)
    let option: JSON = command == "list" ? ["name":"tally", "type":2, "options":[["name":"list", "type":1]]]
                                         : ["name":command, "type":1]
    let interaction = try decode(Interaction.self, [
        "id":"250", "application_id":"100", "guild_id":"43", "type":2,
        "member":["roles":[], "user":["id":"51", "username":"test", "discriminator":"0"]],
        "data":["id":"150", "name":command == "status" ? "fbi" : "fbi-admin", "type":1, "options":[option]],
        "token":"dummy", "version":1, "entitlements":[]
    ])
    let second = try decode(Gateway.MessageCreate.self, message(["id":"2"]))
    let edit = try decode(DiscordChannel.PartialMessage.self, ["id":"1", "channel_id":"50", "guild_id":"42", "content":"changed"])
    let (events, input) = AsyncStream<Gateway.Event>.makeStream()
    let received = ReceivedMessages()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands,
                               diagnostic: { Issue.record("\($0)") }) { event, settings, policy in
        await received.receive(event, settings, policy)
        guard event.messageID == 1 else { return }
        defer { input.finish() }
        do {
            try await store.transaction {
                input.yield(.init(opcode: .dispatch, data: .messageCreate(second)))
                input.yield(.init(opcode: .dispatch, data: .messageUpdate(edit)))
                input.yield(.init(opcode: .dispatch, data: .interactionCreate(interaction)))
                let deadline = ContinuousClock.now + .seconds(2)
                while await client.calls.isEmpty, ContinuousClock.now < deadline {
                    try await Task.sleep(for: .milliseconds(5))
                }
                #expect(!event.isCurrent())
                let call = try #require(await client.calls.first)
                let callback = try call.json(as: JSON.self)
                #expect(callback["type"] as? Int == 5)
                #expect((callback["data"] as? JSON)?["flags"] as? Int == 64)
            }
        } catch { Issue.record(error) }
    }
    do {
        let server = guild(channels: [["id":"50", "type":0]])
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, server)))
        input.yield(try .init(opcode: .dispatch, data: .messageCreate(decode(Gateway.MessageCreate.self, message(["id":"1"])))))
        try await gateway.run(events)
        #expect(await received.entries.map { $0.0.messageID } == [1, 2])
        #expect(await client.calls.count == 2)
    } catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

@Test("Interactions and edits bypass a stalled delivery even with a full queue", arguments: [1, 300, 302])
private func interactionsDuringDelivery(count: Int) async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "42",
    ])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient([.init(204), .init()])
    let commands = DiscordCommands(client: client, settings: settings, store: store)
    let interaction = try decode(Interaction.self, [
        "id": "250", "application_id": "100", "guild_id": "42", "type": 2,
        "data": ["id": "150", "name": "cia", "type": 1, "options": [["name": "status", "type": 1]]],
        "token": "dummy-interaction", "version": 1, "entitlements": [],
    ])
    let originals = try (1...count).map { id in
        try Gateway.Event(opcode: .dispatch, data: .messageCreate(decode(Gateway.MessageCreate.self, message(["id": String(id)]))))
    }
    let edit = try decode(DiscordChannel.PartialMessage.self, ["id":"1", "channel_id":"50", "guild_id":"42", "content":"edited"])
    let (events, input) = AsyncStream<Gateway.Event>.makeStream()
    let received = ReceivedMessages()
    let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100, diagnostic: { _ in })
    let limit = 300
    let admitted = UInt64(min(limit, count))
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands, pendingLimit: limit, diagnostic: { log in
        let full = count > 256 && log.hasPrefix("Gateway delivery queue full")
        let skipped = count > limit && (log.hasPrefix("Gateway backlog limit") || log.hasPrefix("Message intake resumed after skipping 2 "))
        #expect(full || skipped, "\(log)")
    }) { event, settings, policy in
        await received.receive(event, settings, policy)
        if event.messageID == 1 {
            #expect(event.isCurrent())
            for original in originals.dropFirst() { input.yield(original) }
            input.yield(.init(opcode: .dispatch, data: .messageUpdate(edit)))
            input.yield(.init(opcode: .dispatch, data: .interactionCreate(interaction)))
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            while await client.calls.isEmpty, ContinuousClock.now < deadline {
                try? await Task.sleep(for: .milliseconds(5))
            }
            #expect(await !client.calls.isEmpty, "The interaction must reach Discord before message delivery returns.")
            #expect(!event.isCurrent(), "The edit must reach the in-flight message before the connection closes.")
            let board = try? await store.leaderboard("js", for: 42)
            #expect(board?.entries.isEmpty == true, "Later tallies must never overtake the first one.")
        }
        await pipeline.handle(event, settings: settings, eligibility: policy)
        if event.messageID == admitted { input.finish() }
    }
    let channel: JSON = ["id": "50", "type": 0]
    input.yield(try .init(opcode: .dispatch, data: .guildCreate(decode(Gateway.GuildCreate.self, guild(channels: [channel])))))
    input.yield(originals[0])
    // Bound the input even if a regression drops the message before its handler starts.
    let watchdog = Task {
        do { try await Task.sleep(for: .seconds(5)) } catch { return }
        input.finish()
    }
    defer { watchdog.cancel() }
    do { try await gateway.run(events) }
    catch {
        try? await store.close()
        throw error
    }
    #expect(await client.calls.count == 2)
    #expect(await received.entries.map { $0.0.messageID } == Array(UInt64(1)...admitted))
    #expect(try await store.leaderboard("js", for: 42).entries.map(\.count) == [admitted])
    if admitted > 256 {
        #expect(await received.currentIDs == [1] + Array((admitted - 255)...admitted))
    }
    try await store.close()
}

/// Feed the burst while the first delivery is suspended, then keep the connection open until the queue drains.
private actor PendingInputs {
    private var events: ArraySlice<Gateway.Event>
    private var first = true
    private let entered: AsyncStream<Void>
    private let release: AsyncStream<Void>.Continuation
    private let drained: AsyncStream<Void>
    private let beforeRelease: @Sendable () async -> Void

    init(_ events: [Gateway.Event.Payload], entered: AsyncStream<Void>, release: AsyncStream<Void>.Continuation,
         drained: AsyncStream<Void>, beforeRelease: @escaping @Sendable () async -> Void = {}) {
        self.events = events.map { Gateway.Event(opcode: .dispatch, data: $0) }[...]
        self.entered = entered
        self.release = release
        self.drained = drained
        self.beforeRelease = beforeRelease
    }

    func next() async -> Gateway.Event? {
        if first {
            first = false
            return events.popFirst()
        }
        for await _ in entered {}
        let event = events.popFirst()
        if event == nil {
            await beforeRelease()
            release.finish()
            for await _ in drained {}
        }
        return event
    }
}

private enum RecordingRestriction: CaseIterable { case disabled, user, role, missingRoles, parent, reenlisted, allowed }

@Test("Queued originals require permission at receipt and the same enlistment at delivery",
      arguments: RecordingRestriction.allCases)
private func queuedRecordingRestriction(_ restriction: RecordingRestriction) async throws {
    let config = try StartupSettings(environment: ["DISCORD_TOKEN":"dummy", "CIABOT_DB":":memory:", "CIABOT_DEV_GUILD_ID":"42"])
    let store = try await GuildStore.open(settings: config)
    let client = RecordingDiscordClient(restriction == .missingRoles ? [.init(json: #"{"roles":[]}"#)] : [])
    let commands = DiscordCommands(client: client, settings: config, store: store)
    let scores = RecordedScoring()
    let diagnostic: @Sendable (String) -> Void = { Issue.record("\($0)") }
    let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100,
        topicModel: TopicScoring(state: { .ready }, similarities: scores.score), diagnostic: diagnostic)
    let (entered, start) = AsyncStream<Void>.makeStream()
    let (released, release) = AsyncStream<Void>.makeStream()
    let (drained, drain) = AsyncStream<Void>.makeStream()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands, diagnostic: diagnostic) {
        event, settings, policy in
        if event.messageID == 1 {
            start.finish()
            for await _ in released {}
        } else {
            #expect(policy.canTally)
            await pipeline.handle(event, settings: settings, eligibility: policy)
            drain.finish()
        }
    }
    let watchdog = Task {
        do { try await Task.sleep(for: .seconds(8)) } catch { return }
        Issue.record("Gateway did not drain queued recording test")
        start.finish()
        release.finish()
        drain.finish()
    }
    defer { watchdog.cancel() }
    do {
        let server = guild(channels: [["id":"10", "type":0], ["id":"20", "type":0]], threads: [["id":"50", "type":11, "parent_id":"10"]])
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, server)))
        try await store.updateSettings(for: 42) { $0.dossiersEnabled = true; $0.randomChance = 0 }
        let now = Date(timeIntervalSince1970: 1767323045)
        try #require(try await store.enlist(for: 42, user: 4194304, at: now) { _ in true })
        try await store.updateSettings(for: 42) {
            switch restriction {
            case .disabled: $0.dossiersEnabled = false
            case .user: $0.exclusions = [.init(target: .user(4194304), features: [.dossiers])]
            case .role, .missingRoles: $0.exclusions = [.init(target: .role(77), features: [.dossiers])]
            case .parent: $0.channelsCover = .everything; $0.channelMode = .deny; $0.channels = [10]
            default: break
            }
        }
        let burst = try [1, 2].map { id in
            Gateway.Event.Payload.messageCreate(try decode(Gateway.MessageCreate.self, message([
                "id": String(id), "channel_id": id == 1 ? "20" : "50",
                "content": "kitten playing", "member": id == 2 && restriction == .missingRoles ? [:] : ["roles": ["77"]]
            ])))
        }
        // Intake already observed both messages, but the first delivery is still suspended.
        let inputs = PendingInputs(burst, entered: entered, release: release, drained: drained) {
            do {
                try await store.updateSettings(for: 42) {
                    $0.dossiersEnabled = true
                    // The current role lookup can authorize a tally, never historical recording.
                    $0.exclusions = restriction == .missingRoles ? [.init(target: .role(77), features: [.tallies])] : []
                    $0.channelMode = .all
                    $0.channels = []
                }
                if restriction == .reenlisted {
                    try await store.forget(for: 42, user: 4194304)
                    try await store.enlist(for: 42, user: 4194304, at: now) { _ in true }
                }
            } catch { Issue.record(error) }
        }
        try await gateway.run(AsyncStream(unfolding: { await inputs.next() }))
        let snapshot = try #require(try await store.dossier(for: 42, user: 4194304, now: now))
        let expected = restriction == .allowed ? 1 : 0
        #expect(snapshot.days.count == expected)
        #expect(scores.texts.count == expected)
        #expect(await client.calls.count == (restriction == .missingRoles ? 1 : 0))
        try await store.close()
    } catch { try? await store.close(); throw error }
}

@Test("Edited, deleted and interrupted creates still reach tallies, while embed unfurls preserve delivery",
      arguments: [false, true])
private func pendingCreates(newSession: Bool) async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "42",
    ])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient()
    let commands = DiscordCommands(client: client, settings: settings, store: store)
    let received = ReceivedMessages()
    let (entered, started) = AsyncStream<Void>.makeStream()
    let (released, release) = AsyncStream<Void>.makeStream()
    let (drained, drain) = AsyncStream<Void>.makeStream()
    let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store, botUserID: 100, diagnostic: { _ in })
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands,
                               diagnostic: { Issue.record("\($0)") }) { event, settings, eligibility in
        if event.messageID == 1 {
            #expect(event.isCurrent())
            started.finish()
            for await _ in released {}
            #expect(!event.isCurrent(), "An edit observed during delivery must be visible to that operation.")
        }
        await received.receive(event, settings, eligibility)
        await pipeline.handle(event, settings: settings, eligibility: eligibility)
        if event.messageID == 10 { drain.finish() }
    }
    let channel: JSON = ["id": "50", "type": 0]
    let details = try decode(Gateway.GuildCreate.self, guild(channels: [channel]))
    try await gateway.handle(.guildCreate(details))
    func update(_ id: Int, _ changes: JSON) throws -> Gateway.Event.Payload {
        var object: JSON = ["id": String(id), "channel_id": "50", "guild_id": "42"]
        object.merge(changes) { _, new in new }
        return .messageUpdate(try decode(DiscordChannel.PartialMessage.self, object))
    }
    var events = try (1...10).map { id in
        // Source 2 has no cached channel. Its queued edit must suppress even a context lookup.
        Gateway.Event.Payload.messageCreate(try decode(Gateway.MessageCreate.self, message(["id": String(id), "channel_id": id == 2 ? "51" : "50"])))
    }
    events.append(events[1]) // Duplicate delivery while the same original is still queued.
    events += try [
        update(1, ["content": "changed while delivering"]),
        update(2, ["channel_id": "51", "content": "changed while queued"]),
        .messageDelete(decode(Gateway.MessageDelete.self, ["id": "3", "channel_id": "50", "guild_id": "42"])),
        .messageDeleteBulk(decode(Gateway.MessageDeleteBulk.self, ["ids": ["4", "5"], "channel_id": "50", "guild_id": "42"])),
        update(6, ["content": "js", "embeds": [["type": "link"]], "attachments": [], "flags": 0]),
        update(6, ["flags": 4, "embeds": []]), // Our own preview suppression is also a MESSAGE_UPDATE.
        update(7, ["edited_timestamp": "2026-01-02T04:05:06.000000+00:00"]),
        update(8, ["attachments": [["id": "22", "filename": "f", "size": 1, "url": "url", "proxy_url": "url"]]]),
        update(9, ["message_reference": ["type": 1, "message_id": "99"]]),
        update(10, ["flags": 1 << 14]),
    ]
    if newSession {
        events.append(.ready(try decode(Gateway.Ready.self, [
            "v": 10, "user": bot, "guilds": [["id": "42"]], "session_id": "new", "application": ["id": "100"],
        ])))
        events.append(.guildCreate(details))
    }
    let inputs = PendingInputs(events, entered: entered, release: release, drained: drained)
    let watchdog = Task {
        do { try await Task.sleep(for: .seconds(5)) } catch { return }
        Issue.record("Timed out waiting for gateway intake or message delivery")
        started.finish()
        release.finish()
        drain.finish()
    }
    defer { watchdog.cancel() }
    do {
        try await gateway.run(AsyncStream(unfolding: { await inputs.next() }))
        #expect(await received.entries.map { $0.0.messageID } == Array(UInt64(1)...10))
        #expect(await received.currentIDs == (newSession ? [] : [6]))
        let entries = try await store.leaderboard("js", for: 42).entries
        #expect(entries.map(\.userID) == [4_194_304])
        #expect(entries.map(\.count) == [10])
        #expect(await client.calls.isEmpty)
    } catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

private enum GatewayBoundary: CaseIterable {
    case reconnect, invalidSession, hello, ready, resumed, endOfStream, streamError

    func event() throws -> Gateway.Event? {
        switch self {
        case .reconnect: return .init(opcode: .reconnect)
        case .invalidSession: return .init(opcode: .invalidSession, data: .invalidSession(canResume: true))
        case .hello: return .init(opcode: .hello, data: .hello(try decode(Gateway.Hello.self, ["heartbeat_interval": 45000])))
        case .ready:
            return .init(opcode: .dispatch, data: .ready(try decode(Gateway.Ready.self, [
                "v": 10, "user": bot, "guilds": [], "session_id": "new", "application": ["id": "100"],
            ])))
        case .resumed: return .init(opcode: .dispatch, data: .resumed)
        case .endOfStream, .streamError: return nil
        }
    }
}

@Test("Container readiness requires a successful gateway handshake and expires without heartbeat ACKs",
      arguments: [GatewayBoundary.hello, .reconnect, .invalidSession])
private func gatewayReadiness(_ boundary: GatewayBoundary) throws {
    let file = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: file) }
    let now = Date(timeIntervalSince1970: 1_000)
    let hello = try #require(try GatewayBoundary.hello.event())
    let ack = Gateway.Event(opcode: .heartbeatAccepted)
    func deadline() throws -> Int {
        try #require(Int(try String(contentsOf: file, encoding: .utf8)))
    }

    try Data("9999".utf8).write(to: file)
    var readiness = try GatewayReadiness(file: file)
    #expect(!FileManager.default.fileExists(atPath: file.path))
    try readiness.observe(hello, now: now)
    try readiness.observe(ack, now: now)
    #expect(!FileManager.default.fileExists(atPath: file.path))

    try readiness.observe(#require(try GatewayBoundary.ready.event()), now: now)
    #expect(try deadline() == 1090)
    try readiness.observe(ack, now: now.addingTimeInterval(45))
    #expect(try deadline() == 1135)

    try readiness.observe(#require(try boundary.event()), now: now)
    try readiness.observe(ack, now: now)
    #expect(!FileManager.default.fileExists(atPath: file.path))
    try readiness.observe(hello, now: now)
    try readiness.observe(#require(try GatewayBoundary.resumed.event()), now: now)
    #expect(try deadline() == 1090)
}

@Test("Gateway intake clears readiness when the event stream closes", arguments: [false, true])
private func gatewayReadinessStreamClosure(throwsOnClose: Bool) async throws {
    struct Closed: Error {}
    let file = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: file) }
    var readiness = try GatewayReadiness(file: file)
    try readiness.observe(#require(try GatewayBoundary.hello.event()))
    try readiness.observe(#require(try GatewayBoundary.ready.event()))
    try #require(FileManager.default.fileExists(atPath: file.path))
    let events = AsyncThrowingStream<Gateway.Event, any Error> { stream in
        if throwsOnClose { stream.finish(throwing: Closed()) } else { stream.finish() }
    }
    try await withGateway { gateway, _, _, _ in
        do {
            try await gateway.run(events, readiness: readiness)
            #expect(!throwsOnClose)
        } catch is Closed { #expect(throwsOnClose) }
    }
    #expect(!FileManager.default.fileExists(atPath: file.path))
}

@Test("Gateway connection boundaries invalidate the source and its replay while delivery is still suspended",
      arguments: GatewayBoundary.allCases)
private func connectionBoundary(_ boundary: GatewayBoundary) async throws {
    struct Disconnected: Error {}
    let (events, input) = AsyncThrowingStream<Gateway.Event, any Error>.makeStream()
    let boundaryEvent = try boundary.event()
    try await withGateway(onMessage: { message, _, _ in
        #expect(message.isCurrent() && message.replayIsPresent(888))
        if let boundaryEvent {
            input.yield(boundaryEvent)
        } else if boundary == .streamError {
            input.finish(throwing: Disconnected())
        } else {
            input.finish()
        }
        let deadline = ContinuousClock.now.advanced(by: .seconds(3))
        while message.isCurrent() && ContinuousClock.now < deadline { try? await Task.sleep(for: .milliseconds(2)) }
        #expect(!message.isCurrent() && !message.replayIsPresent(888))
        input.finish()
    }) { gateway, _, _, _ in
        let details = try decode(Gateway.GuildCreate.self, guild(channels: [["id": "50", "type": 0]]))
        try await gateway.handle(.guildCreate(details))
        input.yield(.init(opcode: .dispatch, data: .messageCreate(try decode(Gateway.MessageCreate.self, message()))))
        do { try await gateway.run(events) } catch is Disconnected { #expect(boundary == .streamError) }
    }
}

@Test("Replay tracking observes conflicting edits, single and bulk deletes, and fails closed on overflow")
private func replayDeletes() async throws {
    let (messages, delivered) = AsyncStream<GatewayMessage>.makeStream()
    let (released, release) = AsyncStream<Void>.makeStream()
    try await withGateway(onMessage: { message, _, _ in
        delivered.yield(message)
        delivered.finish()
        for await _ in released {}
    }) { gateway, _, _, _ in
        let details = try decode(Gateway.GuildCreate.self, guild(channels: [["id": "50", "type": 0]]))
        try await gateway.handle(.guildCreate(details))
        let raw = try decode(Gateway.MessageCreate.self, message())
        async let processing: Void = gateway.handle(.messageCreate(raw))
        defer { release.finish() }
        for await source in messages {
            let author = ReplayAuthor(username: "member", defaultAvatarURL: "https://example.invalid/avatar.png")
            func updateReplay(_ id: UInt64, fields: JSON) async throws {
                var record: JSON = ["id": String(id), "channel_id": "50"]
                record.merge(fields) { _, new in new }
                try await gateway.handle(.messageUpdate(decode(DiscordChannel.PartialMessage.self, record)))
            }
            source.watchReplay(690, "replacement", author)
            try await updateReplay(690, fields: ["content": "replacement", "embeds": [["type": "link"]]])
            try await updateReplay(691, fields: ["content": "unrelated"])
            #expect(source.replayIsPresent(690))
            try await updateReplay(690, fields: ["content": "overwritten"])
            #expect(!source.replayIsPresent(690))
            source.watchReplay(691, "replacement", author)
            try await updateReplay(691, fields: ["flags": 4, "embeds": []])
            #expect(source.replayIsPresent(691))
            try await updateReplay(691, fields: ["author": ["id": "10", "username": "different", "discriminator": "0000"]])
            #expect(!source.replayIsPresent(691))
            try await gateway.handle(.messageDelete(decode(Gateway.MessageDelete.self, [
                "id": "701", "channel_id": "51", "guild_id": "42",
            ])))
            try await gateway.handle(.messageDelete(decode(Gateway.MessageDelete.self, [
                "id": "700", "channel_id": "50", "guild_id": "42",
            ])))
            #expect(!source.replayIsPresent(700) && source.replayIsPresent(701))
            try await gateway.handle(.messageDeleteBulk(decode(Gateway.MessageDeleteBulk.self, [
                "ids": ["701", "702"], "channel_id": "50", "guild_id": "42",
            ])))
            #expect(!source.replayIsPresent(701) && !source.replayIsPresent(702))
            #expect(source.isCurrent() && source.replayIsPresent(703))
            for lower in [1000, 1100] {
                try await gateway.handle(.messageDeleteBulk(decode(Gateway.MessageDeleteBulk.self, [
                    "ids": (lower..<lower + 100).map(String.init), "channel_id": "50", "guild_id": "42",
                ])))
            }
            #expect(source.isCurrent() && !source.replayIsPresent(703))
        }
        release.finish()
        try await processing
    }
}

@Suite struct SyncGatewayTests {
    @Test(arguments: [true, false]) func electionAtIntake(act: Bool) async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_DEV_GUILD_ID": "2", "CIABOT_SYNC_MODE": "both", "CIABOT_SYNC_ROLE_GUILD": "2",
            "CIABOT_SYNC_ROLES": "none", "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": String(act)])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let received = ReceivedMessages()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }, messageHandler: received.receive)
        #expect(SyncPresence.advertised(settings.syncState)?.status == (act ? .online : .afk))
        let event = try #require(try GatewayBoundary.ready.event()?.data)
        try await gateway.handle(event)
        var group = guild("2", channels: [["id": "50", "type": 0]])
        let peer: JSON = ["id": "9", "username": "peer", "discriminator": "0", "bot": true]
        group["presences"] = [["user": peer, "status": "online", "client_status": [:]]]
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, group)))
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild("4", channels: [["id": "50", "type": 0]]))))
        let id = try #require((1...100).first { SyncElection.winner(message: UInt64($0), bot: 3, act: true, onlinePeers: [9]) == 9 })
        func send(_ guild: String = "2") async throws {
            try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(["id": String(id), "guild_id": guild]))))
        }
        func status(_ status: String) async throws {
            try await gateway.handle(.presenceUpdate(decode(Gateway.PresenceUpdate.self,
                ["user": peer, "guild_id": "2", "status": status, "client_status": [:], "activities": []])))
        }
        try await send()
        #expect(await received.entries.isEmpty)
        try await gateway.handle(#require(try GatewayBoundary.hello.event()?.data))
        #expect(await sync.activeGuild == nil)
        try await send()
        #expect(await received.entries.isEmpty)
        try await gateway.handle(.resumed)
        try await send("4")
        for value in ["idle", "dnd", "offline", "invisible"] {
            try await status(value)
            try await send()
        }
        try await status("online")
        await gateway.presenceRefused()
        try await status("online")
        try await send()
        #expect(await received.entries.count == (act ? 6 : 1))
        await sync.shutdown()
        try await store.close()
    }
}

private func waitForGatewayCondition(_ condition: () async -> Bool) async -> Bool {
    let deadline = ContinuousClock.now + .seconds(3)
    while ContinuousClock.now < deadline, !Task.isCancelled {
        if await condition() { return true }
        try? await Task.sleep(for: .milliseconds(5))
    }
    return false
}

private actor PresenceRequests {
    private(set) var entries: [Gateway.RequestGuildMembers] = []

    func record(_ request: Gateway.RequestGuildMembers) { entries.append(request) }
}

private actor PeerMembership {
    private let staleResponse: AsyncStream<Void>
    private(set) var requests = 0
    private var left = false

    init(staleResponse: AsyncStream<Void>) { self.staleResponse = staleResponse }

    func leave() { left = true }

    func get() async -> RecordingDiscordClient.Reply {
        requests += 1
        let absent = RecordingDiscordClient.Reply(404, json: #"{"code":10007,"message":"Unknown Member"}"#)
        if requests == 1 {
            for await _ in staleResponse {}
            return absent
        }
        return left ? absent : .init(200, json: #"{"roles":[],"flags":0}"#)
    }
}

private actor SyncChannelVisibility {
    private(set) var publicChannel = false
    private(set) var rejected = false
    private(set) var closeHandled = false

    func openChannel() { publicChannel = true }
    func rejectChannel() { rejected = true }
    func markCloseHandled() { closeHandled = true }
}

private actor SyncPermissionRecheck {
    private var armed = false
    private(set) var entered = false
    func arm() { armed = true }
    func waitIfArmed(_ blocked: AsyncStream<Void>) async {
        guard armed else { return }
        entered = true
        for await _ in blocked {}
    }
}

private enum SyncStartup: CaseIterable { case roleOnly, state, disconnect, initialDisconnect }

extension SyncGatewayTests {
    @Test("A transport close stops uploads immediately and resume requires fresh privacy checks", arguments: [true, false])
    func transportClosePausesUploads(publicChannel: Bool) async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: settings)
        try await store.observe(2)
        let channel = TestSyncChannel()
        let visibility = SyncChannelVisibility()
        let client = RecordingDiscordClient { call in
            if case .api(.getChannel) = call.request.endpoint, await visibility.publicChannel {
                return .init(200, json: SyncChannelTests.channel(denyEveryone: false))
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3, download: channel.download) { message in
            if message.hasPrefix("Sync is disabled.") { Task { await visibility.rejectChannel() } }
        }
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }) { _, _, _ in }
        let connection = GatewayConnection()
        connection.watch(manager: 42)
        var logger = Logger(label: "GatewayManager") { _ in GatewayCloseMonitor(observe: connection.observe) }
        logger[metadataKey: "gateway-id"] = "42"
        let hello = try #require(try GatewayBoundary.hello.event())
        let ready = try #require(try GatewayBoundary.ready.event())
        let resumed = try #require(try GatewayBoundary.resumed.event())
        let (events, input) = AsyncStream<Gateway.Event>.makeStream()
        let (closed, allowClose) = AsyncStream<Void>.makeStream()
        let running = Task {
            try await GatewayCloseMonitor.run(manager: 42, closes: connection.closes, disconnected: {
                for await _ in closed {}
                await gateway.socketClosed()
                await visibility.markCloseHandled()
            }) {
                try await gateway.run(events, connection: connection)
            }
        }
        defer { allowClose.finish(); input.finish(); running.cancel() }
        func establish(_ handshake: Gateway.Event) {
            logger.debug("Decoded event", metadata: ["opcode": .string(Gateway.Opcode.hello.description)])
            input.yield(hello)
            input.yield(handshake)
        }
        establish(ready)
        try #require(await waitForGatewayCondition { await sync.activeGuild == 2 })

        logger.debug("Received connection close notification. Will try to reconnect", metadata: ["code": "nil"])
        try await store.setRaadsScore(44, for: 2, user: 7)
        #expect(try await sync.push(guild: 2) == false)
        #expect(await channel.uploads.isEmpty)
        if publicChannel {
            allowClose.finish()
            #expect(await waitForGatewayCondition { await sync.activeGuild == nil })
            await visibility.openChannel()
        }
        establish(resumed)
        if publicChannel {
            #expect(await waitForGatewayCondition { await visibility.rejected })
            #expect(try await sync.push(guild: 2) == false)
            #expect(await channel.uploads.isEmpty)
        } else {
            #expect(await waitForGatewayCondition { await channel.uploads.count == 1 })
            allowClose.finish()
            #expect(await waitForGatewayCondition { await visibility.closeHandled })
            #expect(await sync.activeGuild == 2)
        }
        input.finish()
        #expect(try await running.value == false)
        await sync.shutdown()
        try await store.close()
    }

    private static func peerStatus(_ status: String) throws -> Gateway.Event.Payload {
        .presenceUpdate(try decode(Gateway.PresenceUpdate.self, [
            "user": ["id": "9"], "guild_id": "2", "status": status, "client_status": [:], "activities": [],
        ]))
    }

    private static func peerWins(_ id: Int) -> Bool {
        SyncElection.winner(message: UInt64(id), bot: 3, act: true, onlinePeers: [9]) == 9
    }

    @Test("Sync startup leaves interactions responsive and keeps the presence at receipt", arguments: SyncStartup.allCases)
    fileprivate func responsivenessDuringStartup(_ startup: SyncStartup) async throws {
        let roleOnly = startup == .roleOnly
        let initialDisconnect = startup == .initialDisconnect
        let blockChannelLookup = roleOnly || initialDisconnect
        var env = ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "2",
                   "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_COMMAND_NAME": "fbi"]
        if roleOnly { env["CIABOT_SYNC_ROLE_GUILD"] = "2"; env["CIABOT_SYNC_ROLES"] = "none" }
        if initialDisconnect { env["CIABOT_SYNC_ACT"] = "false" }
        let settings = try StartupSettings(environment: env)
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let (permissionsBlocked, releasePermissions) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.getChannel(let id)) where blockChannelLookup && id == "1",
                 .api(.listMessages(let id)) where !blockChannelLookup && id == "1":
                for await _ in blocked {}
            case .api(.getGuild(let id)) where initialDisconnect && id == "2":
                for await _ in permissionsBlocked {}
            case .api(.createInteractionResponse): return .init(204)
            case .api(.updateOriginalInteractionResponse): return .init()
            default: break
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let received = ReceivedMessages()
        let pipeline = initialDisconnect ? GatewayEvents.makePipeline(client: client, replayWrites: client, store: store,
                                                                       botUserID: 3, diagnostic: { _ in }) : nil
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }) { message, settings, eligibility in
            await received.receive(message, settings, eligibility)
            await pipeline?.handle(message, settings: settings, eligibility: eligibility)
        }
        let interaction = try decode(Interaction.self, [
            "id": "250", "application_id": "100", "guild_id": "4", "type": 2,
            "member": ["roles": [], "user": ["id": "51", "username": "test", "discriminator": "0"]],
            "data": ["id": "150", "name": "fbi", "type": 1, "options": [["name": "status", "type": 1]]],
            "token": "dummy", "version": 1, "entitlements": [],
        ])
        let losing = Array((1...100).filter(Self.peerWins).prefix(2))
        try #require(losing.count == 2)
        let creates = try losing.map {
            try decode(Gateway.MessageCreate.self, message(["id": String($0), "guild_id": "2"]))
        }
        let details = try decode(Gateway.GuildCreate.self, guild("2", channels: [["id": "50", "type": 0]]))
        var payloads: [Gateway.Event.Payload] = try [
            .guildCreate(details),
            Self.peerStatus("online"), .messageCreate(creates[0]), Self.peerStatus("offline"),
            .messageCreate(creates[1]), Self.peerStatus("online"),
        ]
        let unrelated = losing.map { $0 + 100 }
        if initialDisconnect {
            let elsewhere = try decode(Gateway.GuildCreate.self, guild("4", channels: [["id": "51", "type": 0]]))
            payloads.append(.guildCreate(elsewhere))
            payloads += try unrelated.map {
                .messageCreate(try decode(Gateway.MessageCreate.self,
                    message(["id": String($0), "guild_id": "4", "channel_id": "51"])))
            }
        }
        let ready = try #require(try GatewayBoundary.ready.event())
        let (events, input) = AsyncStream<Gateway.Event>.makeStream()
        let running = Task { try await gateway.run(events) }
        defer { release.finish(); releasePermissions.finish(); input.finish(); running.cancel() }
        input.yield(ready)
        #expect(await waitForGatewayCondition {
            await client.calls.contains {
                switch $0.request.endpoint {
                case .api(.getChannel(let id)): return blockChannelLookup && id == "1"
                case .api(.listMessages): return !blockChannelLookup
                default: return false
                }
            }
        })
        for payload in payloads { input.yield(.init(opcode: .dispatch, data: payload)) }
        if startup == .disconnect || initialDisconnect { input.yield(.init(opcode: .reconnect)) }
        let replayedUnrelated = unrelated[0] + 200
        if initialDisconnect {
            let inSyncGuild = try decode(Gateway.MessageCreate.self,
                message(["id": String(losing[0] + 200), "guild_id": "2"]))
            let outsideSync = try decode(Gateway.MessageCreate.self,
                message(["id": String(replayedUnrelated), "guild_id": "4", "channel_id": "51"]))
            input.yield(.init(opcode: .dispatch, data: .messageCreate(inSyncGuild)))
            input.yield(.init(opcode: .dispatch, data: .messageCreate(outsideSync)))
        }
        input.yield(.init(opcode: .dispatch, data: .interactionCreate(interaction)))
        #expect(await waitForGatewayCondition {
            await client.calls.contains { if case .api(.createInteractionResponse) = $0.request.endpoint { true } else { false } }
        })
        if roleOnly { #expect(await waitForGatewayCondition { await received.entries.count == 2 }) }
        else if startup == .state || initialDisconnect { #expect(await received.entries.isEmpty) }
        release.finish()
        let expected = initialDisconnect ? (unrelated + [replayedUnrelated]).map(UInt64.init) :
            (roleOnly ? losing.map(UInt64.init) : [UInt64(losing[1])])
        #expect(await waitForGatewayCondition { await received.entries.map { $0.0.messageID } == expected })
        releasePermissions.finish()
        input.finish()
        try await running.value
        if initialDisconnect {
            #expect(await received.currentIDs.isEmpty)
            #expect(try await store.leaderboard("js", for: 2).entries.isEmpty)
            #expect(try await store.leaderboard("js", for: 4).entries.map(\.count) == [3])
        }
        #expect(await sync.activeGuild == nil)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A large sync guild discovers peers omitted from its initial presence list")
    func largeGuildDiscoversPresence() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "3,9"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            if case .api(.listGuildApplicationCommands) = call.request.endpoint { return .init(json: "[]") }
            if case .api(.getChannel(let id)) = call.request.endpoint, id == "1" {
                for await _ in blocked {}
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let received = ReceivedMessages()
        let requests = PresenceRequests()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }, messageHandler: received.receive)
        let (events, input) = AsyncStream<Gateway.Event>.makeStream()
        let running = Task { try await gateway.run(events, requestPeerPresences: { await requests.record($0) }) }
        defer { release.finish(); input.finish(); running.cancel() }
        input.yield(try #require(try GatewayBoundary.ready.event()))
        try #require(await waitForGatewayCondition {
            await client.calls.contains { if case .api(.getChannel(let id)) = $0.request.endpoint { id == "1" } else { false } }
        })

        func guildDetails(_ id: String, members: Int) throws -> Gateway.Event.Payload {
            var group = guild(id, channels: [["id": "50", "type": 0]])
            group["member_count"] = members
            group["large"] = true
            return .guildCreate(try decode(Gateway.GuildCreate.self, group))
        }
        let large = try guildDetails("2", members: 75_001)
        try await gateway.handle(guildDetails("4", members: 80_000))
        try await gateway.handle(large)
        release.finish()
        try #require(await waitForGatewayCondition { await requests.entries.count == 1 })
        let first = try #require(await requests.entries.first)
        #expect(first.guild_id == "2" && first.user_ids == ["9"] && first.limit == 1 && first.presences == true)
        let firstNonce = try #require(first.nonce)
        #expect(firstNonce.utf8.count <= 32)

        let losing = (1...100).filter(Self.peerWins)
        try #require(losing.count >= 4)
        func send(_ offset: Int) async throws {
            try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self,
                message(["id": String(losing[offset]), "guild_id": "2"]))))
        }
        func chunk(_ nonce: String) throws -> Gateway.Event.Payload {
            .guildMembersChunk(try decode(Gateway.GuildMembersChunk.self, [
                "guild_id": "2", "members": [["user": ["id": "9", "username": "peer", "discriminator": "0"], "roles": []]],
                "chunk_index": 0, "chunk_count": 1, "nonce": nonce,
                "presences": [["user": ["id": "9"], "status": "online", "client_status": [:]]],
            ]))
        }

        try await gateway.handle(chunk("different-request"))
        try await send(0)
        try await gateway.handle(chunk(firstNonce))
        try await send(1)
        #expect(await received.entries.map { $0.0.messageID } == [UInt64(losing[0])])

        input.yield(try #require(try GatewayBoundary.hello.event()))
        input.yield(try #require(try GatewayBoundary.resumed.event()))
        try #require(await waitForGatewayCondition { await requests.entries.count == 2 })
        let secondNonce = try #require(await requests.entries.last?.nonce)
        #expect(secondNonce != firstNonce)
        try await gateway.handle(Self.peerStatus("offline"))
        try await gateway.handle(chunk(secondNonce))
        try await send(2)
        #expect(await received.entries.map { $0.0.messageID } == [UInt64(losing[0]), UInt64(losing[2])])

        try await gateway.handle(guildDetails("2", members: 75_000))
        try await gateway.handle(large)
        try #require(await waitForGatewayCondition { await requests.entries.count == 3 })
        let thirdNonce = try #require(await requests.entries.last?.nonce)
        await gateway.presenceRefused()
        try await gateway.handle(large)
        try await gateway.handle(chunk(thirdNonce))
        try await send(3)
        #expect(await received.entries.map { $0.0.messageID } == [UInt64(losing[0]), UInt64(losing[2]), UInt64(losing[3])])
        #expect(await requests.entries.count == 3)
        input.finish()
        try await running.value
        await sync.shutdown()
        try await store.close()
    }

    @Test("A departed peer is evicted without a gateway member removal, and a stale probe preserves a rejoin")
    func peerDepartureWithoutMemberEvents() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_DEV_GUILD_ID": "2", "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let (staleResponse, release) = AsyncStream<Void>.makeStream()
        let member = PeerMembership(staleResponse: staleResponse)
        let client = RecordingDiscordClient { call in
            if case .api(.getGuildMember(let guild, let user)) = call.request.endpoint, user == "9" {
                #expect(guild == "2")
                return await member.get()
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let received = ReceivedMessages()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands, sync: sync,
                                    state: settings.syncState, presenceInterval: .milliseconds(20), diagnostic: { _ in },
                                    messageHandler: received.receive)
        #expect(await sync.ready() == 2)
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild("2", channels: [["id": "50", "type": 0]]))))
        try await gateway.handle(Self.peerStatus("online"))
        let losing = try #require((1...100).first(where: Self.peerWins))
        let create = try decode(Gateway.MessageCreate.self, message(["id": String(losing), "guild_id": "2"]))
        let (events, input) = AsyncStream<Gateway.Event>.makeStream()
        let running = Task { try await gateway.run(events) }
        defer { release.finish(); input.finish(); running.cancel() }
        #expect(await waitForGatewayCondition { await member.requests == 1 })
        try await gateway.handle(Self.peerStatus("offline"))
        try await gateway.handle(Self.peerStatus("online"))
        try await gateway.handle(.messageCreate(create))
        #expect(await received.entries.isEmpty)
        release.finish()
        #expect(await waitForGatewayCondition { await member.requests >= 2 })
        try await gateway.handle(.messageCreate(create))
        #expect(await received.entries.isEmpty)
        await member.leave()
        #expect(await waitForGatewayCondition {
            try? await gateway.handle(.messageCreate(create))
            return await received.entries.count == 1
        })
        input.finish()
        try await running.value
        await sync.shutdown()
        try await store.close()
    }

    @Test("A role change during the first membership lookup invalidates the permission check")
    func permissionsChangeDuringValidation() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let visibility = SyncChannelVisibility()
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.getChannel) where await visibility.publicChannel:
                return .init(200, json: SyncChannelTests.channel(denyEveryone: false))
            case .api(.getGuildMember):
                for await _ in blocked {}
            default: break
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let ready = try #require(try GatewayBoundary.ready.event()?.data)
        let validation = try #require(await sync.gatewayUpdate(ready))
        let waiting = await waitForGatewayCondition {
            await client.calls.contains { if case .api(.getGuildMember) = $0.request.endpoint { true } else { false } }
        }
        await visibility.openChannel()
        let change = try decode(Gateway.GuildRoleDelete.self, ["guild_id": "2", "role_id": "17"])
        _ = await sync.gatewayUpdate(.guildRoleDelete(change))
        release.finish()
        #expect(waiting)
        #expect(await validation.value == nil)
        #expect(await sync.activeGuild == nil)
        #expect(await sync.gatewayUpdate(ready) == nil)
        #expect(await channel.uploads.isEmpty)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A fresh session checks channel privacy before restarting sync", arguments: [GatewayBoundary.ready, .resumed])
    fileprivate func freshSessionChecksPrivacy(_ boundary: GatewayBoundary) async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let visibility = SyncChannelVisibility()
        let client = RecordingDiscordClient { call in
            if case .api(.getChannel) = call.request.endpoint, await visibility.publicChannel {
                return .init(200, json: SyncChannelTests.channel(denyEveryone: false))
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        #expect(await sync.ready() == 2)
        await visibility.openChannel()
        let fresh = try #require(try boundary.event()?.data)
        let validation = try #require(await sync.gatewayUpdate(fresh))
        #expect(await validation.value == nil)
        #expect(try await sync.push(guild: 2) == false)
        #expect(await sync.ready() == nil)
        #expect(await channel.uploads.isEmpty)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A gateway channel update blocks state uploads when the private channel becomes public")
    func channelUpdateRevalidatesBeforeUploading() async throws {
        let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_DEV_GUILD_ID": "2", "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: settings)
        let channel = TestSyncChannel()
        let visibility = SyncChannelVisibility()
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            if case .api(.getChannel(let id)) = call.request.endpoint, id == "1", await visibility.publicChannel {
                for await _ in blocked {}
                return .init(200, json: SyncChannelTests.channel(denyEveryone: false))
            }
            return try await channel.respond(call)
        }
        let sync = DiscordSync(client: client, store: store, settings: settings, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let received = ReceivedMessages()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }, messageHandler: received.receive)
        #expect(await sync.ready() == 2)
        let unrelated = try decode(Gateway.GuildCreate.self, guild("4", channels: [["id": "50", "type": 0]]))
        try await gateway.handle(.guildCreate(unrelated))
        await visibility.openChannel()
        let update = try DiscordGlobalConfiguration.decoder.decode(DiscordChannel.self,
            from: Data(SyncChannelTests.channel(denyEveryone: false).utf8))
        try await gateway.handle(.channelUpdate(update))
        #expect(await sync.activeGuild == nil)
        let elsewhere = try decode(Gateway.MessageCreate.self, message(["guild_id": "4"]))
        let delivery = Task { try await gateway.handle(.messageCreate(elsewhere)) }
        defer { release.finish(); delivery.cancel() }
        #expect(await waitForGatewayCondition { await received.entries.map { $0.0.guildID } == [4] })
        try await store.setRaadsScore(44, for: 2, user: 7)
        #expect(try await sync.push(guild: 2) == false)
        release.finish()
        try await delivery.value
        #expect(await sync.ready() == nil)
        #expect(await client.calls.filter { if case .api(.getChannel) = $0.request.endpoint { true } else { false } }.count >= 2)
        #expect(await channel.uploads.isEmpty)
        await sync.shutdown()
        try await store.close()
    }

    @Test("A stalled sync recheck keeps unrelated effects and counts available", arguments: [2, 272])
    func recheckKeepsOtherGuildMoving(winners: Int) async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let channel = TestSyncChannel()
        let recheck = SyncPermissionRecheck()
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let client = RecordingDiscordClient { call in
            if case .api(.listGuildApplicationCommands) = call.request.endpoint { return .init(json: "[]") }
            if case .api(.addMessageReaction) = call.request.endpoint { return .init(204) }
            if case .api(.getGuild(let guild)) = call.request.endpoint, guild == "2" {
                await recheck.waitIfArmed(blocked)
            }
            return try await channel.respond(call)
        }
        let now = Date(timeIntervalSince1970: 1_767_323_045)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: channel.download, now: { now }, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: config, store: store)
        let received = ReceivedMessages()
        let limit = 272
        let diagnostic: @Sendable (String) -> Void = { log in
            #expect(winners == limit && log.hasPrefix("Gateway delivery queue full"), "\(log)")
        }
        let pipeline = GatewayEvents.makePipeline(client: client, replayWrites: client, store: store,
                                                   botUserID: 3, diagnostic: diagnostic)
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: config.syncState, pendingLimit: limit, diagnostic: diagnostic) {
            message, settings, policy in
            await pipeline.handle(message, settings: settings, eligibility: policy)
            await received.receive(message, settings, policy)
        }
        for id: UInt64 in [2, 4] {
            var server = guild(String(id), channels: [["id": "50", "type": 0]])
            server["owner_id"] = "3"
            let details = try decode(Gateway.GuildCreate.self, server)
            try await gateway.handle(.guildCreate(details))
            try await store.updateSettings(for: id) { $0.enabled = false }
        }
        try #require(await sync.ready() == 2)
        await recheck.arm()
        let (events, input) = AsyncStream<Gateway.Event>.makeStream()
        let running = Task { try await gateway.run(events) }
        defer { release.finish(); input.finish(); running.cancel() }
        func send(_ payload: Gateway.Event.Payload) { input.yield(.init(opcode: .dispatch, data: payload)) }
        func sendMessage(_ id: Int, in guild: String) throws {
            send(.messageCreate(try decode(Gateway.MessageCreate.self,
                message(["id": String(id), "guild_id": guild]))))
        }
        let update = try DiscordGlobalConfiguration.decoder.decode(DiscordChannel.self,
            from: Data(SyncChannelTests.channel(denyEveryone: true).utf8))
        send(.channelUpdate(update))
        try #require(await waitForGatewayCondition { await recheck.entered })
        try send(Self.peerStatus("online"))
        let start = Int(SyncRoleProtocol.firstID(at: now))
        let ids = start..<(start + 2000)
        for id in ids.lazy.filter(Self.peerWins).prefix(limit + 1) { try sendMessage(id, in: "2") }
        let accepted = Array(ids.lazy.filter { !Self.peerWins($0) }.prefix(winners))
        for id in accepted { try sendMessage(id, in: "2") }
        let unrelated = start + 3001
        try sendMessage(unrelated, in: "4")
        #expect(await waitForGatewayCondition { await received.currentIDs == [UInt64(unrelated)] })
        #expect(await received.entries.map { $0.0.guildID } == [4])
        #expect(await client.calls.contains {
            if case .api(.addMessageReaction(_, let target, _)) = $0.request.endpoint {
                return target.rawValue == String(unrelated)
            }
            return false
        })
        #expect(try await store.leaderboard("js", for: 4).entries.map(\.count) == [1])

        release.finish()
        let ordered = ([unrelated] + accepted).map(UInt64.init)
        #expect(await waitForGatewayCondition { await received.entries.map { $0.0.messageID } == ordered })
        input.finish()
        try await running.value
        #expect(try await store.leaderboard("js", for: 2).entries.map(\.count) == [UInt64(winners)])
        await sync.shutdown()
        try await store.close()
    }

    @Test func laterPresenceCannotChangeAQueuedDecision() async throws {
        let config = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_DEV_GUILD_ID": "2", "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
        let store = try await GuildStore.open(settings: config)
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: channel.download, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: config, store: store)
        let received = ReceivedMessages()
        let (entered, start) = AsyncStream<Void>.makeStream()
        let (released, release) = AsyncStream<Void>.makeStream()
        let (drained, drain) = AsyncStream<Void>.makeStream()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: config.syncState, pendingLimit: 3, diagnostic: { _ in }) {
            event, settings, eligibility in
            await received.receive(event, settings, eligibility)
            if event.messageID == 1 {
                start.finish()
                for await _ in released {}
            }
            if event.messageID == 999 { drain.finish() }
        }
        #expect(await sync.ready() == 2)
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild("2", channels: [["id": "50", "type": 0]]))))
        func create(_ id: Int) throws -> Gateway.Event.Payload {
            .messageCreate(try decode(Gateway.MessageCreate.self, message(["id": String(id), "guild_id": "2"])))
        }
        func status(_ status: String) throws -> Gateway.Event.Payload {
            .presenceUpdate(try decode(Gateway.PresenceUpdate.self,
                ["user": ["id": "9"], "guild_id": "2", "status": status, "client_status": [:], "activities": []]))
        }
        let losingIDs = (2...100).filter { SyncElection.winner(message: UInt64($0), bot: 3, act: true, onlinePeers: [9]) == 9 }
        let admitted = try #require(losingIDs.first)
        var burst = try [create(1), create(admitted), status("online")]
        burst += try losingIDs.dropFirst().map(create)
        burst += try [status("offline"), create(999), status("online")]
        let watchdog = Task {
            do { try await Task.sleep(for: .seconds(6)) } catch { return }
            Issue.record("Timed out waiting for the queued election")
            start.finish(); release.finish(); drain.finish()
        }
        let inputs = PendingInputs(burst, entered: entered, release: release, drained: drained)
        try await gateway.run(AsyncStream(unfolding: { await inputs.next() }))
        watchdog.cancel()
        #expect(await received.entries.map { $0.0.messageID } == [1, UInt64(admitted), 999])
        await sync.shutdown()
        try await store.close()
    }

    @Test(arguments: [true, false]) func ordinaryMessagesWhenStateIsUnavailable(roleOnly: Bool) async throws {
        var env = ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "2",
                   "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9", "CIABOT_SYNC_ACT": "false"]
        if roleOnly { env["CIABOT_SYNC_ROLE_GUILD"] = "2"; env["CIABOT_SYNC_ROLES"] = "none" }
        let config = try StartupSettings(environment: env)
        let store = try await GuildStore.open(settings: config)
        let channel = TestSyncChannel(publicChannel: !roleOnly)
        let client = RecordingDiscordClient(responder: channel.respond)
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, diagnostic: { _ in })
        let commands = DiscordCommands(client: client, settings: config, store: store)
        let received = ReceivedMessages()
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: config.syncState, diagnostic: { _ in }, messageHandler: received.receive)
        try await gateway.handle(#require(try GatewayBoundary.ready.event()?.data))
        try await gateway.handle(.resumed)
        #expect(try await sync.push(guild: 2) == false)
        try await gateway.handle(.guildCreate(decode(Gateway.GuildCreate.self, guild("2", channels: [["id": "50", "type": 0]]))))
        try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(["guild_id": "2"]))))
        #expect(await received.entries.count == 1)
        #expect(await channel.reads == 0)
        #expect(await channel.uploads.isEmpty)
        #expect(try await store.syncCursor(guild: 2, channel: 1) == nil)
        if roleOnly { #expect(SyncPresence.advertised(config.syncState) == nil) }
        await sync.shutdown()
        try await store.close()
    }
}
