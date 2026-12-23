import DiscordBM
import Foundation
import Testing

@testable import CIABot
@testable import CIABotCore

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
    replies: [RecordingDiscordClient.Reply], devGuild: String? = nil, database: LostCommitResponseDatabase? = nil,
    _ body: (DiscordCommands, RecordingDiscordClient, GuildStore, Diagnostics) async throws -> Void
) async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    var environment = ["DISCORD_TOKEN": botToken, "STATE_DIRECTORY": directory.path]
    environment["CIABOT_DEV_GUILD_ID"] = devGuild
    let settings = try StartupSettings(environment: environment)
    let store: GuildStore
    if let database { store = GuildStore(database: database) }
    else { store = try await GuildStore.open(settings: settings) }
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
    guild: String? = "42", resolved: JSONObject? = nil, member: JSONObject? = nil
) throws -> Interaction {
    var data: JSONObject = ["id": "150", "name": root, "type": 1, "options": options]
    data["resolved"] = resolved
    var event: JSONObject = [
        "id": "250", "application_id": "100", "type": type, "data": data,
        "token": interactionToken, "version": 1, "entitlements": [],
    ]
    event["guild_id"] = guild
    event["member"] = member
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
    try verifyDisabledMentions(message)
    return message
}

private func verifyDisabledMentions(_ message: JSONObject) throws {
    let mentions = try #require(message["allowed_mentions"] as? JSONObject)
    #expect((mentions["parse"] as? [String]) == [])
    #expect(mentions["replied_user"] as? Bool == false)
    #expect(mentions["users"] == nil && mentions["roles"] == nil)
    #expect(message["allowedMentions"] == nil)
}

private func verifyDeferral(_ call: Call) throws {
    let data = try verifyCallback(call, type: 5)
    #expect(data["flags"] as? Int == 64)
}

@discardableResult
private func verifyEdit(_ call: Call) throws -> JSONObject {
    guard case let .api(.updateOriginalInteractionResponse(app, token)) = call.request.endpoint else {
        Issue.record("Expected an edit of the deferred interaction response"); return [:]
    }
    #expect(app.rawValue == "100" && token == interactionToken)
    let message = try call.json(as: JSONObject.self)
    try verifyDisabledMentions(message)
    #expect(message["flags"] == nil && message["type"] == nil)
    return message
}

@Test("Bulk registration replaces renamed roots and preserves guild permissions", arguments: [false, true])
private func registerGlobalCommands(development: Bool) async throws {
    let devGuild = development ? "42" : nil
    try await withAdapter(replies: Array(repeating: .init(json: "[]"), count: 3), devGuild: devGuild) { original, client, store, log in
        try await original.register()
        for name in ["fbi", "agency"] {
            var environment = ["DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": name]
            environment["CIABOT_DEV_GUILD_ID"] = devGuild
            let renamed = DiscordCommands(client: client, settings: try StartupSettings(environment: environment),
                                          store: store, diagnostic: log.add)
            try await renamed.register()
        }
        let calls = await client.calls
        try #require(calls.count == 3)
        for (call, name) in zip(calls, ["cia", "fbi", "agency"]) {
            switch call.request.endpoint {
            case let .api(.bulkSetApplicationCommands(app)) where !development: #expect(app.rawValue == "100")
            case let .api(.bulkSetGuildApplicationCommands(app, guild)) where development:
                #expect(app.rawValue == "100" && guild.rawValue == devGuild)
            default: Issue.record("Expected a bulk replacement in the configured scope"); return
            }
            #expect(call.body == .json)
            let roots = try call.json(as: [JSONObject].self)
            #expect(Set(roots.compactMap { $0["name"] as? String }) == Set([name, name + "-admin"]))
            for root in roots {
                #expect((root["contexts"] as? [Int]) == (development ? nil : [0]))
                let mod = root["name"] as? String == name + "-admin"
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
            let general = try #require(roots.first { $0["name"] as? String == name })
            let leaves = try #require(general["options"] as? [JSONObject])
            let board = try #require(leaves.first { $0["name"] as? String == "leaderboard" })
            #expect(board["type"] as? Int == 1)
            let tally = try #require(groups.first { $0["name"] as? String == "tally" })
            #expect(tally["type"] as? Int == 2)
            let boardFields = try #require(board["options"] as? [JSONObject])
            #expect(boardFields.first?["name"] as? String == "tally" && boardFields.first?["autocomplete"] as? Bool == true)
            let raads = try #require(leaves.first { $0["name"] as? String == "raads" })
            let routes = try #require(raads["options"] as? [JSONObject])
            let scores = try #require(routes.first { $0["name"] as? String == "leaderboard" })
            #expect(scores["type"] as? Int == 1)
            #expect(scores["options"] == nil)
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
        #expect(try calls[0].json(as: [JSONObject].self).count == 2)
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
    try await withAdapter(replies: Array(repeating: .init(204), count: 7)) { commands, client, store, _ in
        let settings = sub("set", [
            ["name": "base_chance", "type": 4, "value": 17], ["name": "enabled", "type": 5, "value": false],
        ])
        await commands.handle(try interaction("cia-admin", options: [settings]))
        let allowed = group("channels", sub("allow", [["name": "channel", "type": 7, "value": "43"]]))
        await commands.handle(try interaction("cia-admin", options: [allowed], resolved: ["channels": ["43": ["id": "43", "type": 0]]]))
        await commands.handle(try interaction("cia", options: [sub("leaderboard", [["name": "tally", "type": 3, "value": "JS"]])]))
        await commands.handle(try interaction("cia", options: [sub("leaderboard", [["name": "tally", "type": 3, "value": "unknown"]])]))
        await commands.handle(try interaction("cia-admin", options: [sub("resume")], guild: nil))
        let saved = try await store.settings(for: 42)
        #expect(!saved.enabled && saved.baseChance == 17 && saved.channels == [43])
        let calls = await client.calls
        try #require(calls.count == 7)
        try verifyDeferral(calls[0])
        try verifyEdit(calls[1])
        try verifyDeferral(calls[2])
        try verifyEdit(calls[3])
        let board = try verifyMessage(calls[4], ephemeral: false)
        #expect((board["content"] as? String)?.contains("Biggest JS enjoyers") == true)
        let missing = try verifyMessage(calls[5], ephemeral: true)
        #expect((missing["content"] as? String)?.contains("/cia-admin tally list") == true)
        let dm = try verifyMessage(calls[6], ephemeral: true)
        #expect((dm["content"] as? String)?.lowercased().contains("server") == true)
    }
}

@Test("Autocomplete returns choices and a missing focus cannot execute a deletion")
private func discordAutocomplete() async throws {
    try await withAdapter(replies: [.init(204), .init(204)]) { commands, client, store, _ in
        let chosen: JSONObject = ["name": "tally", "type": 3, "value": "js", "focused": true]
        await commands.handle(try interaction("cia-admin", options: [group("tally", sub("delete", [chosen]))], type: 4))
        await commands.handle(try interaction("cia-admin", options: [group("tally", sub("delete", [["name": "tally", "type": 3, "value": "js"]]))], type: 4))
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
    try await withAdapter(replies: [.init(204), .init()]) { commands, client, store, _ in
        try await store.observe(42)
        let words = (1...24).map { MatchTerm(text: String(repeating: "é", count: 90) + String($0)) }
        _ = try await store.updateTally("js", for: 42) { previous in
            try TallyDefinition(name: previous.name, words: words, reaction: previous.reaction.stored)
        }
        await commands.handle(try interaction("cia-admin", options: [group("tally", sub("list"))]))
        let calls = await client.calls
        try #require(calls.count == 2)
        try verifyDeferral(calls[0])
        let call = calls[1]
        let message = try verifyEdit(call)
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
    try await withAdapter(replies: [.init(json: stickers), .init(204), .init(204), .init(json: stickers), .init()]) {
        commands, client, store, _ in
        let field: JSONObject = ["name": "sticker", "type": 3, "value": "Ca", "focused": true]
        await commands.handle(try interaction("cia-admin", options: [group("embeds", sub("sticker", [field]))], type: 4))
        let pick: JSONObject = ["name": "sticker", "type": 3, "value": "86"]
        await commands.handle(try interaction("cia-admin", options: [group("embeds", sub("sticker", [pick]))]))
        let calls = await client.calls
        try #require(calls.count == 5)
        let data = try verifyCallback(calls[1], type: 8)
        #expect(data["choices"] as? [[String: String]] == [["name": "Cat", "value": "86"]])
        try verifyDeferral(calls[2])
        guard case let .api(.listGuildStickers(guild)) = calls[3].request.endpoint else {
            Issue.record("Expected a sticker lookup after acknowledgement"); return
        }
        #expect(guild.rawValue == "42")
        try verifyEdit(calls[4])
        #expect(try await store.settings(for: 42).trackingSticker == 86)
    }
}

@Test("Sticker lookup and callback failures suppress upstream details and interaction credentials")
private func discordCommandFailures() async throws {
    let failed = RecordingDiscordClient.Reply(500, json: apiErrorText)
    try await withAdapter(replies: [.init(204), failed, .init(), failed, .init(204), failed]) { commands, client, _, log in
        let add = group("embeds", sub("sticker", [["name": "sticker", "type": 3, "value": "12"]]))
        await commands.handle(try interaction("cia-admin", options: [add]))
        let focus = group("embeds", sub("sticker", [["name": "sticker", "type": 3, "value": "", "focused": true]]))
        await commands.handle(try interaction("cia-admin", options: [focus], type: 4))
        await commands.handle(try interaction("cia", options: [sub("status")]))
        let calls = await client.calls
        try #require(calls.count == 6)
        try verifyDeferral(calls[0])
        for lookup in [calls[1], calls[3]] {
            guard case let .api(.listGuildStickers(guild)) = lookup.request.endpoint else {
                Issue.record("Expected a guild sticker lookup"); return
            }
            #expect(guild.rawValue == "42")
        }
        let message = try verifyEdit(calls[2])
        let content = try #require(message["content"] as? String)
        #expect(!content.isEmpty && content.contains("try again"))
        let autocomplete = try verifyCallback(calls[4], type: 8)
        #expect((autocomplete["choices"] as? [JSONObject])?.isEmpty == true)
        #expect(!log.text.isEmpty)
        for secret in [interactionToken, botToken, apiErrorText] {
            #expect(!log.text.contains(secret) && !content.contains(secret))
        }
    }
}

@Test("A rejected acknowledgement skips the sticker lookup and preserves the saved setting")
private func rejectedMutationAcknowledgement() async throws {
    try await withAdapter(replies: [.init(404, json: apiErrorText)]) { commands, client, store, log in
        try await store.observe(42)
        try await store.updateSettings(for: 42) { $0.trackingSticker = 55 }
        let pick: JSONObject = ["name": "sticker", "type": 3, "value": "86"]
        await commands.handle(try interaction("cia-admin", options: [group("embeds", sub("sticker", [pick]))]))
        let calls = await client.calls
        try #require(calls.count == 1)
        try verifyDeferral(calls[0])
        #expect(try await store.settings(for: 42).trackingSticker == 55)
        #expect(log.text.contains("Acknowledge command") && log.text.contains("HTTP 404"))
        #expect(!log.text.contains(apiErrorText) && !log.text.contains(interactionToken))
    }
}

@Test("An unconfirmed slash command write asks the user to check saved state", arguments: [true, false])
private func discordUnconfirmedCommit(writing: Bool) async throws {
    let database = try await LostCommitResponseDatabase()
    await database.loseResponse(writing: writing, after: writing ? 1 : 0)
    try await withAdapter(replies: [.init(204), .init()], database: database) { commands, client, store, log in
        let field: JSONObject = ["name": "tally", "type": 3, "value": "js"]
        let request = writing
            ? try interaction("cia-admin", options: [group("tally", sub("delete", [field]))])
            : try interaction("cia", options: [sub("status")])
        await commands.handle(request)
        let calls = await client.calls
        try #require(calls.count == 2)
        try verifyDeferral(calls[0])
        let reply = try verifyEdit(calls[1])
        let content = try #require(reply["content"] as? String)
        if writing {
            #expect(content == "The change may have been saved. Check the current state before retrying.")
            #expect(try await store.tallies(for: 42).all.isEmpty)
        } else {
            #expect(content == "Something went wrong. Please try again later.")
            #expect(try await store.tallies(for: 42).all.map(\.name) == ["js"])
        }
        #expect(await database.writeCount == (writing ? 2 : 1))
        #expect(!content.contains("PostgreSQL") && !log.text.contains("PostgreSQL"))
    }
}

@Test("A lost guild observation response stops the slash command", arguments: [false, true], [false, true])
private func discordUnconfirmedGuildObservation(existingGuild: Bool, deletesTally: Bool) async throws {
    let database = try await LostCommitResponseDatabase()
    try await withAdapter(replies: [.init(204), .init()], database: database) { commands, client, store, log in
        if existingGuild { try await store.observe(42) }
        let priorWrites = await database.writeCount
        await database.loseResponse(writing: true)
        let field: JSONObject = ["name": "tally", "type": 3, "value": "js"]
        let request = deletesTally
            ? try interaction("cia-admin", options: [group("tally", sub("delete", [field]))])
            : try interaction("cia", options: [sub("status")])
        await commands.handle(request)
        let calls = await client.calls
        try #require(calls.count == 2)
        try verifyDeferral(calls[0])
        let reply = try verifyEdit(calls[1])
        #expect(reply["content"] as? String == "Could not verify server settings. Please try again later.")
        #expect(log.text == "Could not confirm server settings before handling a slash command.")
        #expect(try await store.tallies(for: 42).all.map(\.name) == ["js"])
        #expect(await database.writeCount == priorWrites + 1)
    }
}

@Test("A failed final edit keeps the completed tally change and a duplicate acknowledgement cannot repeat it")
private func failedMutationEdit() async throws {
    try await withAdapter(replies: [.init(204), .init(500, json: apiErrorText), .init(400, json: apiErrorText)]) {
        commands, client, store, log in
        let field: JSONObject = ["name": "tally", "type": 3, "value": "js"]
        let deletion = try interaction("cia-admin", options: [group("tally", sub("delete", [field]))])
        await commands.handle(deletion)
        #expect(try await store.tallies(for: 42).all.isEmpty)
        // Another moderator restores the tally before Discord delivers the same interaction again.
        let restored = try #require(TallyDefinitions.defaults.all.first)
        try await store.createTally(restored, for: 42)
        await commands.handle(deletion)
        #expect(try await store.tallies(for: 42).all.map(\.name) == ["js"])
        let calls = await client.calls
        try #require(calls.count == 3)
        try verifyDeferral(calls[0])
        let edit = try verifyEdit(calls[1])
        #expect((edit["content"] as? String)?.contains("Deleted js") == true)
        try verifyDeferral(calls[2])
        #expect(log.text.contains("HTTP 500") && log.text.contains("HTTP 400"))
        #expect(!log.text.contains(apiErrorText) && !log.text.contains(interactionToken))
    }
}

@Test("Long deferred validation errors upload their full text in the original ephemeral response")
private func deferredAttachment() async throws {
    try await withAdapter(replies: [.init(204), .init()]) { commands, client, store, _ in
        let absent = (1...24).map { String(repeating: "é", count: 90) + String($0) }
        let remove = sub("words-remove", [
            ["name": "tally", "type": 3, "value": "js"],
            ["name": "words", "type": 3, "value": absent.joined(separator: ",")],
        ])
        await commands.handle(try interaction("cia-admin", options: [group("tally", remove)]))
        let calls = await client.calls
        try #require(calls.count == 2)
        try verifyDeferral(calls[0])
        let edit = try verifyEdit(calls[1])
        let attachments = try #require(edit["attachments"] as? [JSONObject])
        #expect(attachments.count == 1 && attachments.first?["filename"] as? String == "errors.txt")
        let file = try #require(calls[1].files.first)
        #expect(calls[1].body == .multipart && calls[1].files.count == 1 && file.filename == "errors.txt")
        let details = absent.map { "“\($0)” isn't a word in this tally." }.joined(separator: "\n")
        #expect(Data(file.data.readableBytesView) == Data(details.utf8))
        #expect(try await store.tallies(for: 42).all.first?.words.count == 1)
    }
}

@Test("Configured names reach status, moderation and command references", arguments: ["fbi", "field-office"])
private func renamedInteractions(name: String) async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 7)) { _, client, store, log in
        let commands = DiscordCommands(client: client, settings: try StartupSettings(environment: [
            "DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": name,
        ]), store: store, diagnostic: log.add)
        await commands.handle(try interaction(name, options: [sub("status")]))
        await commands.handle(try interaction(name + "-admin", options: [sub("pause", [
            ["name": "duration", "type": 3, "value": "forever"],
        ])]))
        let tally: JSONObject = ["name": "tally", "type": 3, "value": "absent"]
        await commands.handle(try interaction(name, options: [sub("leaderboard", [tally])]))
        await commands.handle(try interaction("leaderboard", options: [tally]))
        await commands.handle(try interaction("tally", options: [sub("list")]))
        let calls = await client.calls
        try #require(calls.count == 7)
        try verifyDeferral(calls[0])
        let status = try verifyEdit(calls[1])
        #expect((status["content"] as? String)?.contains("watching") == true)
        try verifyDeferral(calls[2])
        try verifyEdit(calls[3])
        let missing = try verifyMessage(calls[4], ephemeral: true)
        #expect((missing["content"] as? String)?.contains("/\(name)-admin tally list") == true)
        for call in calls.suffix(2) {
            let reply = try verifyMessage(call, ephemeral: true)
            #expect(reply["content"] as? String == "Unknown command.")
        }
    }
}

@Test("Bulk trigger registration and nested edit use the same input limits and result")
private func discordBulkTriggerCommand() async throws {
    try await withAdapter(replies: [.init(json: "[]"), .init(204), .init()]) { commands, client, _, _ in
        try await commands.register()
        await commands.handle(try interaction("cia-admin", options: [group("words", sub("add-bulk", [
            ["name": "words", "type": 3, "value": "tea,TEA"],
        ]))]))
        let calls = await client.calls
        try #require(calls.count == 3)
        let roots = try calls[0].json(as: [JSONObject].self)
        let admin = try #require(roots.first { $0["name"] as? String == "cia-admin" })
        let groups = try #require(admin["options"] as? [JSONObject])
        let words = try #require(groups.first { $0["name"] as? String == "words" })
        let members = try #require(words["options"] as? [JSONObject])
        let bulk = try #require(members.first { $0["name"] as? String == "add-bulk" })
        let fields = try #require(bulk["options"] as? [JSONObject])
        #expect(fields.first?["max_length"] as? Int == 6000 && fields.first?["required"] as? Bool == true)
        try verifyDeferral(calls[1])
        let reply = try verifyEdit(calls[2])
        #expect((reply["content"] as? String)?.contains("Added 1 (word mode)") == true)
    }
}

@Test("Policy commands resolve mentionables, update feature subsets and refuse unresolved choices")
private func policyCommandsInteraction() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 11)) { commands, client, store, _ in
        func run(_ id: String, _ op: String, _ resolved: JSONObject?, _ feature: String? = nil) async throws {
            var options: [JSONObject] = [["name": "who", "type": 9, "value": id]]
            if let feature { options.append(["name": "features", "type": 3, "value": feature]) }
            await commands.handle(try interaction("cia-admin", options: [group("exclude", sub(op, options))], resolved: resolved))
        }
        let user: JSONObject = ["users": ["51": ["id": "51", "username": "Ana", "discriminator": "0"]]]
        func role(_ id: String) -> JSONObject {
            ["roles": [id: ["id": id, "name": "role", "color": 0, "colors": ["primary_color": 0],
                            "position": 1, "hoist": false, "managed": false, "mentionable": true, "permissions": "0", "flags": 0]]]
        }
        try await run("51", "add", user)
        try await run("57", "add", role("57"), "reactions")
        await commands.handle(try interaction("cia-admin", options: [group("exclude", sub("list"))]))
        try await run("51", "remove", user, "redaction")
        try await run("42", "add", role("42"))
        try await run("58", "add", nil)
        let calls = await client.calls
        try #require(calls.count == 11)
        for i in [0, 2, 4, 6, 8] { try verifyDeferral(calls[i]); try verifyEdit(calls[i+1]) }
        let list = try calls[5].json(as: JSONObject.self)
        #expect((list["content"] as? String)?.contains("<@51> excluded from everything.\n<@&57> excluded from reactions.") == true)
        let invalid = try verifyMessage(calls[10], ephemeral: true)
        #expect((invalid["content"] as? String)?.contains("member or role") == true)
        let settings = try await store.settings(for: 42)
        #expect(settings.exclusions.map(\.target) == [.user(51), .role(57)])
        #expect(!settings.exclusions[0].features.contains(.redaction))
    }
}

@Test("Leaderboard skips direct exclusions before lookup and distinguishes departed from unresolved members")
private func filteredLeaderboardInteraction() async throws {
    try await withAdapter(replies: [.init(204), .init(json: #"{"roles":["88"]}"#),
        .init(503), .init(404, json: #"{"code":10007,"message":"Unknown Member"}"#), .init()]) { commands, client, store, log in
        try await store.observe(42)
        try await store.updateSettings(for: 42) {
            $0.exclusions = [Exclusion(target: .user(1), features: [.tallies]), Exclusion(target: .role(88), features: [.tallies])]
            $0.talliesEnabled = false
        }
        for id in 1...4 {
            _ = try await store.recordMatch("js", for: 42, originalAuthorID: UInt64(id), at: Date(timeIntervalSince1970: 999))
        }
        await commands.handle(try interaction("cia", options: [sub("leaderboard", [["name": "tally", "type": 3, "value": "js"]])]))
        let calls = await client.calls
        try #require(calls.count == 5)
        let ack = try verifyCallback(calls[0], type: 5)
        #expect((ack["flags"] as? Int ?? 0) & 64 == 0)
        for (call, id) in zip(calls[1...3], ["2", "3", "4"]) {
            guard case let .api(.getGuildMember(guild, user)) = call.request.endpoint else { Issue.record("Expected role lookup"); return }
            #expect(guild.rawValue == "42" && user.rawValue == id)
        }
        let board = try verifyEdit(calls[4])
        #expect(board["content"] as? String == "Biggest JS enjoyers\n1. <@4> · 1")
        #expect(log.text.contains("Resolve member roles"))
    }
}

@Test("Random redaction percentages round-trip through Discord number options without rounding invalid input")
private func discordRandomRedactionSettings() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 18)) { commands, client, store, _ in
        try await commands.register()
        for value in [0, 0.01, 0.5, 8, 100, -0.01, 100.01, 0.001] {
            let changes = sub("set", [
                ["name": "random_chance", "type": 10, "value": value],
                ["name": "random_word_chance", "type": 10, "value": value],
                ["name": "enabled", "type": 5, "value": value >= 0 && value <= 100 && value != 0.001],
            ])
            await commands.handle(try interaction("cia-admin", options: [changes]))
            let settings = try await store.settings(for: 42)
            let valid = [0,0.01,0.5,8,100].contains(value)
            #expect(settings.randomChance == (valid ? Int((value * 100).rounded()) : 10_000))
            #expect(settings.randomWordChance == settings.randomChance && settings.enabled)
        }
        await commands.handle(try interaction("cia-admin", options: [sub("set", [
            ["name": "random_mode", "type": 3, "value": "keywords"],
        ])]))
        await commands.handle(try interaction("cia", options: [sub("status")]))
        let calls = await client.calls
        try #require(calls.count == 18)
        let roots = try calls[0].json(as: [JSONObject].self)
        let admin = try #require(roots.first { $0["name"] as? String == "cia-admin" })
        let commands = try #require(admin["options"] as? [JSONObject])
        let set = try #require(commands.first { $0["name"] as? String == "set" })
        let options = try #require(set["options"] as? [JSONObject])
        for name in ["random_chance", "random_word_chance"] {
            let field = try #require(options.first { $0["name"] as? String == name })
            #expect(field["type"] as? Int == 10 && field["min_value"] as? Int == 0 && field["max_value"] as? Int == 100)
        }
        try verifyDeferral(calls[1])
        #expect((try verifyEdit(calls[2])["content"] as? String)?.contains("0.5% → 0%") == true)
        #expect((try verifyEdit(calls[calls.count-3])["content"] as? String)?.contains("until the topic model is ready") == true)
        try verifyDeferral(calls[calls.count-2])
        let status = try verifyEdit(calls[calls.count-1])
        #expect((status["content"] as? String)?.contains("Topic model: off") == true)
    }
}

@Test("An unscored member can privately read a zero until its owner forgets it")
private func discordRaadsLeaderboard() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 8)) { commands, client, _, log in
        func run(_ user: String, _ command: String, _ options: [JSONObject] = []) async throws {
            let member: JSONObject = ["user": ["id": user, "username": "Member", "discriminator": "0"], "roles": []]
            await commands.handle(try interaction("cia", options: [group("raads", sub(command, options))], member: member))
        }
        try await run("10", "set", [["name": "score", "type": 4, "value": 0]])
        try await run("20", "leaderboard")
        try await run("10", "forget")
        try await run("20", "leaderboard")

        let expected = [
            "Saved your RAADS-R score: 0. Anyone in this server can see it with `/cia raads leaderboard`.",
            "RAADS-R leaderboard\n1. <@10> — 0", "Deleted your RAADS-R score.",
            "Nobody has saved a RAADS-R score in this server yet.",
        ]
        let calls = await client.calls
        try #require(calls.count == expected.count * 2)
        for (index, text) in expected.enumerated() {
            try verifyDeferral(calls[index * 2])
            #expect(try verifyEdit(calls[index * 2 + 1])["content"] as? String == text)
        }
        #expect(log.text.isEmpty)
    }
}

@Test("A rejected Discord acknowledgement preserves the caller's saved RAADS-R score")
private func rejectedRaadsSet() async throws {
    try await withAdapter(replies: [.init(404, json: apiErrorText), .init(204), .init(204)]) { commands, client, store, log in
        try await store.setRaadsScore(173, for: 42, user: 810)
        let member: JSONObject = ["user": ["id": "810", "username": "Member", "discriminator": "0"], "roles": []]
        let set = sub("set", [["name": "score", "type": 4, "value": 123]])
        await commands.handle(try interaction("cia", options: [group("raads", set)], member: member))
        await commands.handle(try interaction("cia", options: [group("raads", sub("leaderboard"))], member: member))
        let calls = await client.calls
        try #require(calls.count == 3)
        try verifyDeferral(calls[0])
        try verifyDeferral(calls[1])
        #expect(try verifyEdit(calls[2])["content"] as? String == "RAADS-R leaderboard\n1. <@810> — 173")
        #expect(try await store.raadsScore(for: 42, user: 810) == 173)
        #expect(log.text.contains("HTTP 404"))
        for detail in ["810", "173", "123", apiErrorText] { #expect(!log.text.contains(detail)) }
    }
}

@Test("Dossier consent, private and shared views, indistinguishable refusals and deletion")
private func discordDossierCommands() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 20)) { _, client, store, log in
        let commands = DiscordCommands(client: client, settings: try StartupSettings(environment: [
            "DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": "fbi",
        ]), store: store, diagnostic: log.add)
        let caller: JSONObject = ["user": ["id":"50", "username":"Ari", "discriminator":"0"], "nick": "Agent A", "roles":["65"]]
        let other: JSONObject = ["user": ["id":"60", "username":"Visitor", "discriminator":"0"], "roles":[]]
        let target: JSONObject = ["name":"agent", "type":6, "value":"50"]
        let resolved: JSONObject = ["users":["50":["id":"50", "username":"Ari", "discriminator":"0"]],
                                     "members":["50":["nick":"Agent A", "roles":["65"]]]]
        func run(_ leaf: String, _ fields: [JSONObject] = [], member: JSONObject, resolved: JSONObject? = nil) async throws {
            await commands.handle(try interaction("fbi", options: [group("dossier", sub(leaf, fields))], resolved: resolved, member: member))
        }
        try await store.observe(42)
        try await store.updateSettings(for: 42) { $0.dossiersEnabled = true }
        try await run("view", member: caller)
        try await run("enlist", member: caller)
        try await run("enlist", member: caller)
        try await run("view", member: caller)
        try await run("view", [target], member: other, resolved: resolved)
        try await run("view", [target, ["name":"share","type":5,"value":true]], member: other, resolved: resolved)
        try await store.updateSettings(for: 42) { $0.exclusions = [Exclusion(target: .role(65), features: [.dossiers])] }
        try await run("view", [target], member: other, resolved: resolved)
        try await store.updateSettings(for: 42) { $0.dossiersEnabled = false }
        try await run("view", member: caller)
        try await run("forget", member: caller)
        try await run("forget", member: caller)
        let calls = await client.calls
        try #require(calls.count == 20)
        for index in stride(from: 0, to: 20, by: 2) {
            let flags = try verifyCallback(calls[index], type: 5)["flags"] as? Int ?? 0
            #expect((flags & 64 != 0) == (index != 10))
            try verifyEdit(calls[index + 1])
        }
        let consent = try #require(try verifyEdit(calls[3])["content"] as? String)
        for detail in ["No message text", "90", "Anyone in this server", "another bot account", "/fbi dossier forget"] { #expect(consent.contains(detail)) }
        for index in [1,13,15] { #expect(try verifyEdit(calls[index])["content"] as? String == "That dossier is unavailable.") }
        for index in [7,9,11] {
            #expect((try verifyEdit(calls[index])["content"] as? String)?.contains("FILE #0050 — AGENT A") == true)
        }
        #expect(try await store.enlistedCount(for: 42) == 0)
    }
}

@Test("Dossier interests keep built-ins, autocomplete custom entries and remove case-insensitively")
private func adminDossierCommands() async throws {
    try await withAdapter(replies: Array(repeating: .init(204), count: 9)) { commands, client, store, _ in
        func edit(_ leaf: String, value: String) async throws {
            await commands.handle(try interaction("cia-admin", options: [group("dossiers", sub(leaf, [["name":"text", "type":3, "value":value]]))]))
        }
        try await edit("add-interest", value: " stamps ")
        try await edit("add-interest", value: " STAMPS")
        let field: JSONObject = ["name":"text", "type":3, "value":"ST", "focused":true]
        await commands.handle(try interaction("cia-admin", options: [group("dossiers", sub("remove-interest", [field]))], type: 4))
        try await edit("remove-interest", value: "STAMPS")
        await commands.handle(try interaction("cia", options: [sub("status")]))
        let calls = await client.calls
        try #require(calls.count == 9)
        let found = try verifyCallback(calls[4], type: 8)
        #expect(found["choices"] as? [[String:String]] == [["name":"stamps", "value":"stamps"]])
        #expect(try await store.settings(for: 42).dossierInterests.isEmpty)
        try verifyDeferral(calls[7])
        #expect((try verifyEdit(calls[8])["content"] as? String)?.contains("0 enlisted") == true)
    }
}

@Test("Registered topic and policy options reach the renamed Discord tree")
private func policyCommandsRegistrationAndDiagnostics() async throws {
    try await withAdapter(replies: [.init(json: "[]"), .init(204), .init(), .init(204), .init()]) { _, client, store, log in
        let commands = DiscordCommands(client: client, settings: try StartupSettings(environment: [
            "DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": "fbi",
        ]), store: store, topicModel: TopicScoring(state: { .ready }) { _, examples in examples.map { _ in 0.346 } }, diagnostic: log.add)
        try await commands.register()
        let create = sub("create", [
            ["name": "name", "type": 3, "value": "pets"], ["name": "reaction", "type": 3, "value": "🐈"],
            ["name": "topic", "type": 3, "value": "cat,dog"],
        ])
        await commands.handle(try interaction("fbi-admin", options: [group("tally", create)]))
        await commands.handle(try interaction("fbi-admin", options: [group("tally", sub("test", [
            ["name": "text", "type": 3, "value": "Happy cats"],
        ]))]))
        let calls = await client.calls
        try #require(calls.count == 5)
        let roots = try calls[0].json(as: [JSONObject].self)
        let admin = try #require(roots.first { $0["name"] as? String == "fbi-admin" })
        func field(_ path: [String]) throws -> JSONObject {
            var parent = admin
            for segment in path {
                let options = try #require(parent["options"] as? [JSONObject])
                parent = try #require(options.first { $0["name"] as? String == segment })
            }
            return parent
        }
        #expect(try field(["tally", "create", "words"])["required"] as? Bool == false)
        #expect(try field(["tally", "topic", "tally"])["autocomplete"] as? Bool == true)
        #expect(try field(["tally", "test", "text"])["required"] as? Bool == true)
        #expect(try field(["exclude", "add", "who"])["type"] as? Int == 9)
        #expect(try field(["set", "tallies"])["type"] as? Int == 5)
        #expect(try field(["set", "reactions"])["type"] as? Int == 5)
        #expect(try field(["embeds", "add", "upload"])["type"] as? Int == 5)
        #expect(try field(["embeds", "sticker", "chance"])["min_value"] as? Int == 1)
        #expect(try field(["import", "file"])["type"] as? Int == 11)
        #expect(try field(["export", "data"])["type"] as? Int == 5)
        #expect(try field(["dossiers", "remove-interest", "text"])["autocomplete"] as? Bool == true)
        try verifyDeferral(calls[1])
        try verifyEdit(calls[2])
        try verifyDeferral(calls[3])
        let report = try verifyEdit(calls[4])
        #expect(report["content"] as? String == "Keywords: Happy, cats\npets: 35% (threshold 35%) · below threshold")
        #expect(try await store.leaderboard("pets", for: 42).entries.isEmpty)
    }
}

@Test("Channel scope, feature switches and concurrent exclusions preserve each other's edits")
private func policyCommandsLatestSettings() async throws {
    let location = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.createDirectory(at: location, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: location) }
    let store = try await GuildStore.open(settings: try StartupSettings(environment: [
        "DISCORD_TOKEN": botToken, "STATE_DIRECTORY": location.path,
    ]))
    do {
        let dispatch = CommandDispatch(commandName: "fbi", store: store)
        func request(_ path: [String], _ fields: [String: CommandValue]) throws -> CommandRequest {
            try dispatch.definitions.request(guildID: 42, root: "fbi-admin", path: path, options: fields)
        }
        let scope = try request(["channels","scope"], ["covers": .string("everything")])
        let switches = try request(["set"], ["tallies": .boolean(false), "reactions": .boolean(false)])
        let add = try request(["exclude","add"], ["who": .mentionable(.user(55)), "features": .string("tallies")])
        let second = try request(["exclude","add"], ["who": .mentionable(.user(55)), "features": .string("reactions")])
        async let a = dispatch.handle(scope)
        async let b = dispatch.handle(switches)
        async let c = dispatch.handle(add)
        async let d = dispatch.handle(second)
        let (_, changed, _, _) = try await (a, b, c, d)
        guard case .message(let result) = changed else { Issue.record("Expected switch confirmation"); return }
        #expect(result.content.contains("Tallies on → off") && result.content.contains("Personal reactions on → off"))
        let state = try await store.settings(for: 42)
        #expect(state.channelsCover == .everything && !state.talliesEnabled && !state.reactionsEnabled)
        #expect(state.exclusions == [Exclusion(target: .user(55), features: [.tallies,.reactions])])
        guard case .message(let noop) = try await dispatch.handle(add) else { Issue.record("Expected rejection"); return }
        #expect(noop.content.contains("Already excluded"))
        try await store.close()
    } catch { try? await store.close(); throw error }
}

@Test("Dossier views resolve the subject's roles and withhold only inaccessible information")
private func roleFilteredDossierCommands() async throws {
    try await withAdapter(replies: [.init(204), .init(json: #"{"roles":[]}"#), .init(),
        .init(204), .init(503), .init(), .init(204), .init(503), .init()]) { commands, client, store, log in
        let now = Date()
        try await store.observe(42)
        try await store.updateSettings(for: 42) {
            $0.dossiersEnabled = true
            $0.exclusions = [Exclusion(target: .role(80), features: [.tallies])]
        }
        _ = try await store.enlist(for: 42, user: 51, at: now) { _ in true }
        let token = try #require(try await store.enlistment(for: 42, user: 51))
        _ = try await store.recordDossier(token, at: now, channel: 90, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil) { _ in true }
        try await store.createTally(TallyDefinition(name: "a", words: [MatchTerm(text: "test")], reaction: "☕"), for: 42)
        for tally in ["js", "a"] { _ = try await store.recordMatch(tally, for: 42, originalAuthorID: 51, at: now) }
        let view = try interaction("cia", options: [group("dossier", sub("view", [["name":"agent","type":6,"value":"51"]]))],
            resolved: ["users":["51":["id":"51","username":"Subject","discriminator":"0"]]],
            member: ["user":["id":"60","username":"Viewer","discriminator":"0"],"roles":[]])
        await commands.handle(view)
        await commands.handle(view)
        try await store.updateSettings(for: 42) { $0.exclusions = [Exclusion(target: .role(80), features: [.dossiers])] }
        await commands.handle(view)
        let calls = await client.calls
        try #require(calls.count == 9)
        for index in [0,3,6] {
            try verifyDeferral(calls[index])
            guard case let .api(.getGuildMember(guild, subject)) = calls[index+1].request.endpoint else {
                Issue.record("Expected a member lookup before rendering"); return
            }
            #expect(guild.rawValue == "42" && subject.rawValue == "51")
        }
        let visible = try #require(try verifyEdit(calls[2])["content"] as? String)
        #expect(visible.contains("top tally: a (1)"))
        let limited = try #require(try verifyEdit(calls[5])["content"] as? String)
        #expect(limited.contains("FILE #0051") && !limited.contains("top tally:"))
        #expect(try verifyEdit(calls[8])["content"] as? String == "That dossier is unavailable.")
        #expect(log.text.contains("Resolve member roles") && !log.text.contains(interactionToken))
    }
}

@Suite private struct SyncPushTests {
    @Test func acknowledgmentBeforePushAndPrivateReplies() async throws {
        let responses: [RecordingDiscordClient.Reply] = [.init(400)] + Array(repeating: .init(204), count: 8)
        try await withAdapter(replies: responses) { _, client, store, log in
            let settings = try StartupSettings(environment: ["DISCORD_TOKEN": botToken, "CIABOT_COMMAND_NAME": "agency"])
            let commands = DiscordCommands(client: client, settings: settings, store: store, syncPush: { guild, createdAt in
                #expect(createdAt == Date(timeIntervalSince1970: 1_420_070_400))
                let calls = await client.calls
                switch guild {
                case 41:
                    Issue.record("An unacknowledged push started")
                    return true
                case 42:
                    #expect(calls.count == 2)
                    return true
                case 43:
                    return false
                case 44:
                    throw TransferError("Sync attachment exceeds 8 MiB.")
                default:
                    throw URLError(.networkConnectionLost)
                }
            }, diagnostic: log.add)
            for guild in 41...45 {
                await commands.handle(try interaction("agency-admin", options: [group("sync", sub("push"))], guild: String(guild)))
            }
            let calls = await client.calls
            try #require(calls.count == 9)
            for i in [0, 1, 3, 5, 7] { try verifyDeferral(calls[i]) }
            #expect(try verifyEdit(calls[2])["content"] as? String ==
                    "Sent this bot's settings and data to the other bots. Every bot will match this one once it reads them.")
            #expect(try verifyEdit(calls[4])["content"] as? String == "Sync isn't set up for this server.")
            #expect(try verifyEdit(calls[6])["content"] as? String == "Sync attachment exceeds 8 MiB.")
            #expect(try verifyEdit(calls[8])["content"] as? String == "Something went wrong. Please try again later.")
        }
    }
}
