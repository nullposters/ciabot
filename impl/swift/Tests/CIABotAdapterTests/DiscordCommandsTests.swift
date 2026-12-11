import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private let botToken = "dummy-bot-credential"
private let interactionToken = "dummy-interaction-credential"
private let apiErrorText = "dummy-sensitive-upstream-error"
private typealias JSONObject = [String: Any]
private typealias Call = RecordingDiscordClient.Call

private final class Diagnostics: @unchecked Sendable {
    private let lock = NSLock()
    private var entries: [String] = []

    func add(_ entry: String) { lock.withLock { entries.append(entry) } }
    var text: String { lock.withLock { entries.joined(separator: "\n") } }
}

private func withAdapter(
    replies: [RecordingDiscordClient.Reply], devGuild: String? = nil,
    _ body: (DiscordCommands, RecordingDiscordClient, GuildStore, Diagnostics) async throws -> Void
) async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    var environment = ["DISCORD_TOKEN": botToken, "STATE_DIRECTORY": directory.path]
    environment["CIABOT_DEV_GUILD_ID"] = devGuild
    let settings = try StartupSettings(environment: environment)
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient(replies)
    let log = Diagnostics()
    let commands = DiscordCommands(client: client, settings: settings, store: store, diagnostic: log.add)
    do { try await body(commands, client, store, log) }
    catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

/// Decode the same DiscordBM model delivered by the gateway.
private func interaction(
    _ root: String, options: [JSONObject] = [], type: Int = 2,
    guild: String? = "42", resolved: JSONObject? = nil
) throws -> Interaction {
    var data: JSONObject = ["id": "150", "name": root, "type": 1, "options": options]
    data["resolved"] = resolved
    var event: JSONObject = [
        "id": "250", "application_id": "100", "type": type, "data": data,
        "token": interactionToken, "version": 1, "entitlements": [],
    ]
    event["guild_id"] = guild
    return try JSONDecoder().decode(Interaction.self, from: JSONSerialization.data(withJSONObject: event))
}

private func sub(_ name: String, _ options: [JSONObject] = []) -> JSONObject {
    ["name": name, "type": 1, "options": options]
}

private func group(_ name: String, _ subcommand: JSONObject) -> JSONObject {
    ["name": name, "type": 2, "options": [subcommand]]
}

private func verifyCallback(_ call: Call, type: Int) throws -> JSONObject {
    guard case let .api(.createInteractionResponse(id, token)) = call.request.endpoint else {
        Issue.record("Expected an interaction callback"); return [:]
    }
    #expect(id.rawValue == "250" && token == interactionToken)
    let envelope = try call.json(as: JSONObject.self)
    #expect(envelope["type"] as? Int == type)
    return try #require(envelope["data"] as? JSONObject)
}

@discardableResult
private func verifyMessage(_ call: Call, ephemeral: Bool) throws -> JSONObject {
    let message = try verifyCallback(call, type: 4)
    let flags = message["flags"] as? Int ?? 0
    #expect((flags & 64 != 0) == ephemeral)
    let mentions = try #require(message["allowed_mentions"] as? JSONObject)
    #expect((mentions["parse"] as? [String]) == [])
    #expect(mentions["replied_user"] as? Bool != true)
    #expect(message["allowedMentions"] == nil)
    return message
}

@Test("Global bulk registration replaces renamed commands and registers guild contexts and moderator permissions")
private func registerGlobalCommands() async throws {
    try await withAdapter(replies: [.init(json: "[]"), .init(json: "[]")]) { original, client, store, log in
        try await original.register()
        let renamed = DiscordCommands(client: client, settings: try StartupSettings(environment: [
            "DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": "agency",
        ]), store: store, diagnostic: log.add)
        try await renamed.register()
        let calls = await client.calls
        try #require(calls.count == 2)
        for (call, name) in zip(calls, ["cia", "agency"]) {
            guard case let .api(.bulkSetApplicationCommands(id)) = call.request.endpoint else {
                Issue.record("Expected one global bulk replacement"); return
            }
            #expect(id.rawValue == "100" && call.body == .json)
            let roots = try call.json(as: [JSONObject].self)
            #expect(Set(roots.compactMap { $0["name"] as? String }) == Set([name, name + "-admin", "tally", "leaderboard"]))
            for root in roots {
                #expect((root["contexts"] as? [Int]) == [0])
                let mod = root["name"] as? String == "tally" || root["name"] as? String == name + "-admin"
                #expect((root["default_member_permissions"] as? String) == (mod ? "8192" : nil))
            }
            let admin = try #require(roots.first { $0["name"] as? String == name + "-admin" })
            let groups = try #require(admin["options"] as? [JSONObject])
            let words = try #require(groups.first { $0["name"] as? String == "words" })
            #expect(words["type"] as? Int == 2)
            let members = try #require(words["options"] as? [JSONObject])
            let add = try #require(members.first { $0["name"] as? String == "add" })
            #expect(add["type"] as? Int == 1)
            let fields = try #require(add["options"] as? [JSONObject])
            let match = try #require(fields.first { $0["name"] as? String == "match" })
            #expect(match["type"] as? Int == 3 && match["required"] as? Bool == false)
            let choices = try #require(match["choices"] as? [JSONObject])
            #expect(choices.compactMap { $0["value"] as? String } == ["word", "substring"])
            let board = try #require(roots.first { $0["name"] as? String == "leaderboard" })
            let boardFields = try #require(board["options"] as? [JSONObject])
            #expect(boardFields.first?["name"] as? String == "tally" && boardFields.first?["autocomplete"] as? Bool == true)
        }
    }
}

@Test("Registration failure exposes a safe startup error and credential-free diagnostics")
private func failedRegistration() async throws {
    try await withAdapter(replies: [.init(403, json: apiErrorText)]) { commands, _, _, log in
        await #expect(throws: DiscordCommands.RegistrationError.failed) { try await commands.register() }
        #expect(!log.text.isEmpty)
        #expect(!log.text.contains(botToken) && !log.text.contains(apiErrorText))
    }
}

@Test("Development bulk registration only writes the configured guild and skips stale-command checks")
private func registerDevelopmentCommands() async throws {
    try await withAdapter(replies: [.init(json: "[]")], devGuild: "42") { commands, client, _, _ in
        try await commands.register()
        await commands.observeGuild(42)
        await commands.observeGuild(17)
        let calls = await client.calls
        try #require(calls.count == 1)
        guard case let .api(.bulkSetGuildApplicationCommands(app, guild)) = calls[0].request.endpoint else {
            Issue.record("Expected a guild bulk replacement"); return
        }
        #expect(app.rawValue == "100" && guild.rawValue == "42")
        #expect(try calls[0].json(as: [JSONObject].self).count == 4)
    }
}

private let stale = #"[{"id":"1","application_id":"100","type":1,"name":"old-name","description":"From development mode"}]"#

@Test("Global cleanup checks connected and joining guilds once and only clears nonempty registrations")
private func cleanStaleGuildCommands() async throws {
    try await withAdapter(replies: [.init(json: "[]"), .init(json: stale), .init(json: "[]")]) { commands, client, _, _ in
        await commands.observeGuild(40)
        await commands.observeGuild(40)
        async let join: Void = commands.observeGuild(41)
        async let alsoReady: Void = commands.observeGuild(41)
        _ = await (join, alsoReady)
        await commands.observeGuild(41)
        let calls = await client.calls
        try #require(calls.count == 3)
        for (call, guildID) in zip(calls.prefix(2), ["40", "41"]) {
            guard case let .api(.listGuildApplicationCommands(app, guild)) = call.request.endpoint else {
                Issue.record("Expected a guild command lookup"); return
            }
            #expect(app.rawValue == "100" && guild.rawValue == guildID && call.body == .none)
        }
        guard case let .api(.bulkSetGuildApplicationCommands(_, guild)) = calls[2].request.endpoint else {
            Issue.record("Expected a guild cleanup write"); return
        }
        #expect(guild.rawValue == "41")
        #expect(try calls[2].json(as: [JSONObject].self).isEmpty)
    }
}

@Test("Failed guild cleanup can be retried and never logs the upstream response")
private func retryGuildCleanup() async throws {
    let denied = RecordingDiscordClient.Reply(403, json: apiErrorText)
    try await withAdapter(replies: [denied, .init(json: stale), denied, .init(json: stale), .init(json: "[]")]) {
        commands, client, _, log in
        for _ in 0..<4 { await commands.observeGuild(42) }
        let calls = await client.calls
        #expect(calls.map { $0.request.endpoint.httpMethod.rawValue } == ["GET", "GET", "PUT", "GET", "PUT"])
        #expect(!log.text.isEmpty)
        #expect(!log.text.contains(botToken) && !log.text.contains(apiErrorText))
    }
}

@Test("Production interaction decoding serves admin edits, guild-only commands, public boards and private errors")
private func serveDiscordCommands() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 5)) { commands, client, store, _ in
        let settings = sub("set", [
            ["name": "base_chance", "type": 4, "value": 17], ["name": "enabled", "type": 5, "value": false],
        ])
        await commands.handle(try interaction("cia-admin", options: [settings]))
        let allowed = group("channels", sub("allow", [["name": "channel", "type": 7, "value": "43"]]))
        await commands.handle(try interaction("cia-admin", options: [allowed], resolved: ["channels": ["43": ["id": "43", "type": 0]]]))
        await commands.handle(try interaction("leaderboard", options: [["name": "tally", "type": 3, "value": "JS"]]))
        await commands.handle(try interaction("leaderboard", options: [["name": "tally", "type": 3, "value": "unknown"]]))
        await commands.handle(try interaction("cia-admin", options: [sub("resume")], guild: nil))
        let saved = try await store.settings(for: 42)
        #expect(!saved.enabled && saved.baseChance == 17 && saved.channels == [43])
        let calls = await client.calls
        try #require(calls.count == 5)
        try verifyMessage(calls[0], ephemeral: true)
        try verifyMessage(calls[1], ephemeral: true)
        let board = try verifyMessage(calls[2], ephemeral: false)
        #expect((board["content"] as? String)?.contains("Biggest JS enjoyers") == true)
        let missing = try verifyMessage(calls[3], ephemeral: true)
        #expect((missing["content"] as? String)?.contains("/tally list") == true)
        let dm = try verifyMessage(calls[4], ephemeral: true)
        #expect((dm["content"] as? String)?.lowercased().contains("server") == true)
    }
}

@Test("Autocomplete returns choices and a missing focus cannot execute a deletion")
private func discordAutocomplete() async throws {
    try await withAdapter(replies: [.init(204), .init(204)]) { commands, client, store, _ in
        let chosen: JSONObject = ["name": "tally", "type": 3, "value": "js", "focused": true]
        await commands.handle(try interaction("tally", options: [sub("delete", [chosen])], type: 4))
        await commands.handle(try interaction("tally", options: [sub("delete", [["name": "tally", "type": 3, "value": "js"]])], type: 4))
        let calls = await client.calls
        try #require(calls.count == 2)
        let choices = try verifyCallback(calls[0], type: 8)
        #expect(choices["choices"] as? [[String: String]] == [["name": "js", "value": "js"]])
        let invalid = try verifyCallback(calls[1], type: 8)
        #expect((invalid["choices"] as? [JSONObject])?.isEmpty == true)
        #expect(try await store.tallies(for: 42).all.map(\.name) == ["js"])
    }
}

@Test("Long command replies upload the complete UTF-8 list and identify its multipart attachment")
private func discordCommandAttachment() async throws {
    try await withAdapter(replies: [.init(204)]) { commands, client, store, _ in
        try await store.observe(42)
        let words = (1...24).map { MatchTerm(text: String(repeating: "é", count: 90) + String($0)) }
        _ = try await store.updateTally("js", for: 42) { previous in
            try TallyDefinition(name: previous.name, words: words, reaction: previous.reaction.stored)
        }
        await commands.handle(try interaction("tally", options: [sub("list")]))
        let calls = await client.calls
        try #require(calls.count == 1)
        let call = calls[0]
        let message = try verifyMessage(call, ephemeral: true)
        #expect(call.body == .multipart)
        let attachments = try #require(message["attachments"] as? [JSONObject])
        let metadata = try #require(attachments.first)
        #expect(attachments.count == 1 && metadata["filename"] as? String == "tallies.txt")
        #expect(metadata["id"] as? String == "0" || metadata["id"] as? Int == 0)
        let file = try #require(call.files.first)
        #expect(call.files.count == 1 && file.filename == "tallies.txt")
        #expect(Data(file.data.readableBytesView) == Data(("js · 🇧🇦🇩 · " + words.map(\.text).joined(separator: ", ")).utf8))
    }
}

@Test("Discord sticker autocomplete and selection resolve the guild's sticker response")
private func discordStickerCommands() async throws {
    let stickers = #"[{"id":"86","name":"Cat","tags":"cat","type":2,"format_type":1,"guild_id":"42"}]"#
    try await withAdapter(replies: [.init(json: stickers), .init(204), .init(json: stickers), .init(204)]) {
        commands, client, store, _ in
        let field: JSONObject = ["name": "sticker", "type": 3, "value": "Ca", "focused": true]
        await commands.handle(try interaction("cia-admin", options: [group("embeds", sub("sticker", [field]))], type: 4))
        let pick: JSONObject = ["name": "sticker", "type": 3, "value": "86"]
        await commands.handle(try interaction("cia-admin", options: [group("embeds", sub("sticker", [pick]))]))
        let calls = await client.calls
        try #require(calls.count == 4)
        let data = try verifyCallback(calls[1], type: 8)
        #expect(data["choices"] as? [[String: String]] == [["name": "Cat", "value": "86"]])
        try verifyMessage(calls[3], ephemeral: true)
        #expect(try await store.settings(for: 42).trackingSticker == 86)
    }
}

@Test("Sticker lookup and callback failures suppress upstream details and interaction credentials")
private func discordCommandFailures() async throws {
    let failed = RecordingDiscordClient.Reply(500, json: apiErrorText)
    try await withAdapter(replies: [failed, .init(204), failed, .init(204), failed]) { commands, client, _, log in
        let add = group("embeds", sub("sticker", [["name": "sticker", "type": 3, "value": "12"]]))
        await commands.handle(try interaction("cia-admin", options: [add]))
        let focus = group("embeds", sub("sticker", [["name": "sticker", "type": 3, "value": "", "focused": true]]))
        await commands.handle(try interaction("cia-admin", options: [focus], type: 4))
        await commands.handle(try interaction("cia", options: [sub("status")]))
        let calls = await client.calls
        try #require(calls.count == 5)
        for lookup in [calls[0], calls[2]] {
            guard case let .api(.listGuildStickers(guild)) = lookup.request.endpoint else {
                Issue.record("Expected a guild sticker lookup"); return
            }
            #expect(guild.rawValue == "42")
        }
        let message = try verifyMessage(calls[1], ephemeral: true)
        let content = try #require(message["content"] as? String)
        #expect(!content.isEmpty && content.contains("try again"))
        let autocomplete = try verifyCallback(calls[3], type: 8)
        #expect((autocomplete["choices"] as? [JSONObject])?.isEmpty == true)
        #expect(!log.text.isEmpty)
        for secret in [interactionToken, botToken, apiErrorText] {
            #expect(!log.text.contains(secret) && !content.contains(secret))
        }
    }
}
