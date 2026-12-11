import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private typealias JSON = [String: Any]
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
    func receive(_ message: GatewayMessage, _ settings: GuildSettings, _ eligibility: MessageEligibility) {
        entries.append((message, eligibility))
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
                               diagnostic: { Issue.record("\($0)") }, messageHandler: { await messages.receive($0, $1, $2) })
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
            "type": 19, "message_reference": reference, "referenced_message": message(), "flags": 4,
        ]))))
        let (event, eligibility) = try #require(await messages.entries.first)
        #expect(event.guildID == 42 && event.channelID == 50 && event.parentID == 10 && event.authorID == 4194304)
        #expect(event.content == "js" && event.messageID == 60 && event.flags == 4 && event.timestamp.timeIntervalSince1970 == 1767323045)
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
                           sendMessagesInThreads: true, embedLinks: true, addReactions: true))
}

@Test("A slash interaction is answered while an earlier message is still being delivered")
private func interactionsDuringDelivery() async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "42",
    ])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient([.init(204)])
    let commands = DiscordCommands(client: client, settings: settings, store: store)
    let interaction = try decode(Interaction.self, [
        "id": "250", "application_id": "100", "guild_id": "42", "type": 2,
        "data": ["id": "150", "name": "cia", "type": 1, "options": [["name": "status", "type": 1]]],
        "token": "dummy-interaction", "version": 1, "entitlements": [],
    ])
    let (events, input) = AsyncStream<Gateway.Event>.makeStream()
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands,
                               diagnostic: { Issue.record("\($0)") }) { _, _, _ in
        // Trigger a new interaction only once the message handler is already in flight.
        input.yield(.init(opcode: .dispatch, data: .interactionCreate(interaction)))
        input.finish()
        let deadline = ContinuousClock.now.advanced(by: .seconds(3))
        while await client.calls.isEmpty, ContinuousClock.now < deadline {
            try? await Task.sleep(for: .milliseconds(5))
        }
        #expect(await client.calls.count == 1, "The interaction must reach Discord before message delivery returns.")
    }
    let channel: JSON = ["id": "50", "type": 0]
    input.yield(try .init(opcode: .dispatch, data: .guildCreate(decode(Gateway.GuildCreate.self, guild(channels: [channel])))))
    input.yield(try .init(opcode: .dispatch, data: .messageCreate(decode(Gateway.MessageCreate.self, message()))))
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
    #expect(await client.calls.count == 1)
    try await store.close()
}

/// The second input is read only after the first create enters delivery. Finishing input releases that delivery.
private actor PendingInputs {
    private var events: ArraySlice<Gateway.Event>
    private var first = true
    private let entered: AsyncStream<Void>
    private let release: AsyncStream<Void>.Continuation

    init(_ events: [Gateway.Event.Payload], entered: AsyncStream<Void>, release: AsyncStream<Void>.Continuation) {
        self.events = events.map { Gateway.Event(opcode: .dispatch, data: $0) }[...]
        self.entered = entered
        self.release = release
    }

    func next() async -> Gateway.Event? {
        if first {
            first = false
            return events.popFirst()
        }
        for await _ in entered {}
        let event = events.popFirst()
        if event == nil { release.finish() }
        return event
    }
}

@Test("Queued source edits and deletes invalidate delivery, while embed unfurls and normal resumes preserve it",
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
    let gateway = GatewayEvents(client: client, botID: 100, store: store, commands: commands,
                               diagnostic: { Issue.record("\($0)") }) { event, settings, eligibility in
        if event.messageID == 1 {
            #expect(event.isCurrent())
            started.finish()
            for await _ in released {}
            #expect(!event.isCurrent(), "An edit observed during delivery must be visible to that operation.")
        }
        await received.receive(event, settings, eligibility)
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
        Gateway.Event.Payload.messageCreate(try decode(Gateway.MessageCreate.self, message(["id": String(id)])))
    }
    events += try [
        update(1, ["content": "changed while delivering"]),
        update(2, ["content": "changed while queued"]),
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
    } else {
        events.append(.resumed)
    }
    let inputs = PendingInputs(events, entered: entered, release: release)
    let watchdog = Task {
        do { try await Task.sleep(for: .seconds(5)) } catch { return }
        Issue.record("Timed out waiting for gateway intake or message delivery")
        started.finish()
        release.finish()
    }
    defer { watchdog.cancel() }
    do {
        try await gateway.run(AsyncStream(unfolding: { await inputs.next() }))
        #expect(await received.entries.map { $0.0.messageID } == (newSession ? [1] : [1, 6]))
        // Once delivery finishes, the gateway retains no create or invalidation history.
        try await gateway.handle(.messageCreate(decode(Gateway.MessageCreate.self, message(["id": "3"]))))
        #expect(await received.entries.last?.0.messageID == 3)
        #expect(await client.calls.isEmpty)
    } catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}
