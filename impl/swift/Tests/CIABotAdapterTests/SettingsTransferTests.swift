import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

private typealias Object = [String: Any]
private typealias Call = RecordingDiscordClient.Call
private typealias Response = RecordingDiscordClient.Reply

private func interaction(_ route: String, owner: String = "51", guild: String = "42", options: [String: Bool] = [:]) throws -> Interaction {
    let button = route.hasPrefix("import:")
    var fields: [Object] = options.map { ["type": 5, "name": $0.key, "value": $0.value] }
    var command: Object = ["id": "95", "name": "fbi-admin", "type": 1]
    if route == "import" {
        fields.append(["type": 11, "name": "file", "value": "810"])
        command["resolved"] = ["attachments": ["810": [
            "id": "810", "filename": "example", "size": 1, "url": "https://cdn.discordapp.com/attachments/example",
            "proxy_url": "unused",
        ]]]
    }
    command["options"] = [["type": 1, "name": route, "options": fields]]
    let component: Object = ["custom_id": route, "component_type": 2]
    let event: Object = [
        "id": "201", "application_id": "100", "guild_id": guild, "type": button ? 3 : 2,
        "data": button ? component : command, "token": "dummy", "version": 1, "entitlements": [],
        "member": ["roles": [], "user": ["id": owner, "username": "Ada", "discriminator": "0"]],
    ]
    return try JSONDecoder().decode(Interaction.self, from: JSONSerialization.data(withJSONObject: event))
}

private func withTransfer(_ replies: [Response], bytes: Data = Data(),
                          body: (DiscordCommands, RecordingDiscordClient, GuildStore) async throws -> Void) async throws {
    let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_COMMAND_NAME": "fbi"])
    let store = try await GuildStore.open(settings: settings)
    let client = RecordingDiscordClient(replies)
    let commands = DiscordCommands(client: client, settings: settings, store: store, download: { address in
        #expect(address == "https://cdn.discordapp.com/attachments/example")
        return bytes
    }, diagnostic: { Issue.record("\($0)") })
    do {
        try await body(commands, client, store)
        for call in await client.calls {
            switch call.request.endpoint {
            case .api(.createInteractionResponse):
                let deferral = try call.json(as: Object.self)
                #expect(deferral["type"] as? Int == 5)
                #expect((deferral["data"] as? Object)?["flags"] as? Int == 64)
            case .api(.updateOriginalInteractionResponse):
                let data = try call.json(as: Object.self)
                #expect((data["allowed_mentions"] as? Object)?["parse"] as? [String] == [])
            default: break
            }
        }
    } catch {
        try? await store.close()
        throw error
    }
    try await store.close()
}

private let callbacks: [Response] = [.init(204), .init()]
private let inventory: [Response] = [.init(204), .init(json: "[]"), .init(json: "[]"), .init(json: "[]"), .init()]

private func buttons(_ call: Call) throws -> [String] {
    let body = try call.json(as: Object.self)
    let row = try #require((body["components"] as? [Object])?.first)
    let ids = try #require((row["components"] as? [Object])?.compactMap { $0["custom_id"] as? String })
    try #require(ids.count == 2)
    return ids
}

@Suite struct SettingsTransferTests {
    @Test func exportDuringTallyReplacement() async throws {
        let iterations = 16
        try await withTransfer(Array(repeating: callbacks, count: iterations).flatMap { $0 }) { commands, client, store in
            try await store.observe(42)
            let now = Date()
            try await store.recordMatch("js", for: 42, originalAuthorID: 5, at: now)
            // Each swap deletes the previous tally and its counts. Both attachments must
            // describe the same generation, whichever side of the transaction won.
            async let replacements: Void = {
                for i in 0..<iterations {
                    let name = i.isMultiple(of: 2) ? "swift" : "js"
                    let next = try TallyDefinition(name: name, words: [MatchTerm(text: name)], reaction: "👀")
                    try await store.editConfiguration(for: 42, apply: true) { _, definitions in
                        definitions = try TallyDefinitions([next])
                    }
                    try await store.recordMatch(name, for: 42, originalAuthorID: 5, at: now)
                }
            }()
            for _ in 0..<iterations {
                await commands.handle(try interaction("export", options: ["data": true]))
                let files = try #require(await client.calls.last?.files)
                try #require(files.count == 2)
                let settings = String(decoding: files[0].data.readableBytesView, as: UTF8.self)
                let data = try #require(try JSONSerialization.jsonObject(with: Data(files[1].data.readableBytesView)) as? Object)
                let tallies = try #require(data["tallies"] as? [Object])
                try #require(tallies.count == 1)
                let name = try #require(tallies.first?["name"] as? String)
                #expect(settings.contains("tallies = [{ name = \"\(name)\""))
            }
            try await replacements
        }
    }

    @Test func moveBetweenBots() async throws {
        var exported = [Data]()
        try await withTransfer(callbacks) { commands, client, store in
            try await store.observe(42)
            try await store.updateSettings(for: 42) {
                $0.dossiersEnabled = true
                $0.pausedForever = true
                $0.words = (1...250).map { MatchTerm(text: "long trigger \($0)") }
            }
            let now = Date()
            _ = try await store.enlist(for: 42, user: 5, at: now) { _ in true }
            _ = try await store.recordMatch("js", for: 42, originalAuthorID: 5, at: now)
            await commands.handle(try interaction("export", options: ["dossiers": true]))
            let files = try #require(await client.calls.last?.files)
            exported = files.map { Data($0.data.readableBytesView) }
        }
        try #require(exported.count == 2)
        let data = exported[1]
        try await withTransfer(inventory + inventory, bytes: exported[0]) { commands, client, store in
            await commands.handle(try interaction("import"))
            let preview = try #require(await client.calls.last)
            #expect(preview.files.map(\.filename) == ["import-summary.txt"])
            let confirm = try buttons(preview)[0]
            await commands.handle(try interaction(confirm))
            let settings = try await store.settings(for: 42)
            #expect(settings.words.count == 250 && settings.dossiersEnabled && !settings.pausedForever)
            #expect(try await store.enlistedCount(for: 42) == 0)

            let activityClient = RecordingDiscordClient(callbacks + callbacks)
            let startup = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_COMMAND_NAME": "fbi"])
            let activity = DiscordCommands(client: activityClient, settings: startup, store: store, download: { _ in data })
            await activity.handle(try interaction("import"))
            let activityPreview = try #require(await activityClient.calls.last)
            let content = try #require(try activityPreview.json(as: Object.self)["content"] as? String)
            #expect(content.contains("dossier") && content.contains("counts"))
            let confirmActivity = try buttons(activityPreview)[0]
            await activity.handle(try interaction(confirmActivity))
            #expect(try await store.settings(for: 42).pausedForever)
            #expect(try await store.enlistedCount(for: 42) == 1)
            #expect(try await store.leaderboard("js", for: 42).entries.first?.userID == 5)
        }
    }

    @Test func exportOptions() async throws {
        try await withTransfer(callbacks + callbacks + callbacks) { commands, client, store in
            try await store.observe(42)
            try await store.updateSettings(for: 42) { $0.pausedForever = true; $0.dossiersEnabled = true }
            _ = try await store.enlist(for: 42, user: 5, at: Date()) { _ in true }
            await commands.handle(try interaction("export"))
            await commands.handle(try interaction("export", options: ["data": true]))
            await commands.handle(try interaction("export", options: ["dossiers": true]))
            let calls = await client.calls
            try #require(calls.count == 6)
            #expect(calls[1].files.map(\.filename) == ["fbi-settings.toml"])
            for index in [3, 5] {
                let files = calls[index].files
                try #require(files.map(\.filename) == ["fbi-settings.toml", "fbi-data.json"])
                let content = try #require(try calls[index].json(as: Object.self)["content"] as? String)
                #expect(content.contains("settings file first"))
                #expect(content.contains("activity") == (index == 5))
                let data = try #require(try JSONSerialization.jsonObject(with: Data(files[1].data.readableBytesView)) as? Object)
                #expect(data["pause"] as? String == "forever")
                #expect((data["dossiers"] != nil) == (index == 5))
                #expect(!String(decoding: files[0].data.readableBytesView, as: UTF8.self).contains("paused"))
            }
        }
    }

    @Test func confirmationUsesLatestState() async throws {
        let file = Data("format = 1\nenabled = false\ntallies = []\n".utf8)
        try await withTransfer(inventory + callbacks + callbacks + inventory + callbacks, bytes: file) { commands, client, store in
            await commands.handle(try interaction("import"))
            let calls = await client.calls
            try #require(calls.count == 5)
            let ids = try buttons(calls[4])
            #expect(try await store.settings(for: 42).enabled)
            #expect(try await store.tallies(for: 42).all.count == 1)
            await commands.handle(try interaction(ids[0], owner: "52"))
            await commands.handle(try interaction(ids[0], guild: "43"))
            #expect(try await store.settings(for: 42).enabled)
            try await store.updateSettings(for: 42) { $0.bypassPrefix = "!" }
            await commands.handle(try interaction(ids[0]))
            await commands.handle(try interaction(ids[0]))
            let result = try await store.settings(for: 42)
            #expect(!result.enabled && result.bypassPrefix == "!")
            #expect(try await store.tallies(for: 42).all.isEmpty)
            #expect(await client.calls.count == 16)
        }
    }

    @Test func dataWithBOMAndSingleUseButtons() async throws {
        let bytes = Data("\u{feff} \n\t{\"ciabot_data\":1,\"pause\":\"forever\"}".utf8)
        try await withTransfer(Array(repeating: callbacks, count: 6).flatMap { $0 }, bytes: bytes) { commands, client, store in
            await commands.handle(try interaction("import"))
            let first = try buttons(try #require(await client.calls.last))
            await commands.handle(try interaction(first[1]))
            await commands.handle(try interaction(first[0]))
            #expect(try await !store.settings(for: 42).pausedForever)
            await commands.handle(try interaction("import"))
            let next = try buttons(try #require(await client.calls.last))
            let click = try interaction(next[0])
            async let one: Void = commands.handle(click)
            async let two: Void = commands.handle(click)
            _ = await (one, two)
            #expect(try await store.settings(for: 42).pausedForever)
            let calls = await client.calls
            let edits = try calls.suffix(4).compactMap { try $0.json(as: Object.self)["content"] as? String }
            #expect(edits.filter { $0.contains("Applied changes") }.count == 1)
        }
    }

    @Test func invalidOrUnchangedGetsNoButtons() async throws {
        for (data, replies) in [
            (Data("format = 1".utf8), inventory), (Data("format = 1\nenabled = 1".utf8), inventory),
            (Data("{}".utf8), callbacks), (Data(repeating: 65, count: SettingsFile.limit + 1), callbacks),
            (Data(repeating: 65, count: ActivityDataFile.maxBytes + 1), callbacks)
        ] {
            try await withTransfer(replies, bytes: data) { commands, client, store in
                await commands.handle(try interaction("import"))
                let last = try #require(await client.calls.last)
                #expect(try last.json(as: Object.self)["components"] == nil)
                #expect(try await store.settings(for: 42).enabled)
            }
        }
    }
}
