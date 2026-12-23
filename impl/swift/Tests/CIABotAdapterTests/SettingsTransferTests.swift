import DiscordBM
import Foundation
import Testing

@testable import CIABot
@testable import CIABotCore

private typealias Object = [String: Any]
private typealias Call = RecordingDiscordClient.Call
private typealias Response = RecordingDiscordClient.Reply

private func interaction(_ route: String, owner: String = "51", guild: String = "42", options: [String: Bool] = [:],
                         channel: String = "25", parent: String? = nil, roles: [String] = [],
                         permissions: StringBitField<Permission>? = [.administrator]) throws -> Interaction {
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
    var member: Object = ["roles": roles, "user": ["id": owner, "username": "Ada", "discriminator": "0"]]
    if let permissions { member["permissions"] = String(permissions.rawValue) }
    var location: Object = ["id": channel, "type": parent == nil ? 0 : 11]
    if let parent { location["parent_id"] = parent }
    let event: Object = [
        "id": "201", "application_id": "100", "guild_id": guild, "type": button ? 3 : 2,
        "data": button ? component : command, "token": "dummy", "version": 1, "entitlements": [],
        "channel": location, "member": member,
    ]
    return try JSONDecoder().decode(Interaction.self, from: JSONSerialization.data(withJSONObject: event))
}

private func withTransfer(_ replies: [Response], bytes: Data = Data(), database: LostCommitResponseDatabase? = nil,
                          expectDownload: Bool = true,
                          diagnostic: @escaping @Sendable (String) -> Void = { Issue.record("\($0)") },
                          body: (DiscordCommands, RecordingDiscordClient, GuildStore) async throws -> Void) async throws {
    let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_COMMAND_NAME": "fbi"])
    let store: GuildStore
    if let database { store = GuildStore(database: database) }
    else { store = try await GuildStore.open(settings: settings) }
    let client = RecordingDiscordClient(replies)
    let commands = DiscordCommands(client: client, settings: settings, store: store, download: { address in
        #expect(expectDownload, "Unexpected attempt to download the import attachment")
        #expect(address == "https://cdn.discordapp.com/attachments/example")
        return bytes
    }, diagnostic: diagnostic)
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
private let memberPermissions: StringBitField<Permission> = [.viewChannel, .useApplicationCommands]
private let modPermissions: StringBitField<Permission> = [.viewChannel, .useApplicationCommands, .manageMessages]

private func access(_ command: String = "", app: String = "") -> Response {
    let rows = [("100", app), ("95", command)].compactMap { id, permissions -> String? in
        if permissions.isEmpty { return nil }
        return #"{"id":"\#(id)","application_id":"100","guild_id":"42","permissions":[\#(permissions)]}"#
    }
    return .init(json: "[" + rows.joined(separator: ",") + "]")
}

private func buttons(_ call: Call) throws -> [String] {
    let body = try call.json(as: Object.self)
    let row = try #require((body["components"] as? [Object])?.first)
    let ids = try #require((row["components"] as? [Object])?.compactMap { $0["custom_id"] as? String })
    try #require(ids.count == 2)
    return ids
}

@Suite struct SettingsTransferTests {
    @Test("Cancelled inventory stops during an in-flight lookup, even when Discord ignores cancellation",
          arguments: [false, true])
    func cancelInventory(unknown: Bool) async throws {
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let inFlight = Task { for await _ in blocked {} }
        let client = RecordingDiscordClient { call in
            if case .api(.getChannel(let id)) = call.request.endpoint {
                await inFlight.value
                if unknown { return .init(404, json: #"{"code":10003,"message":"Unknown Channel"}"#) }
                return .init(json: #"{"id":"\#(id.rawValue)","type":0,"guild_id":"42"}"#)
            }
            return .init(json: "[]")
        }
        let inventory = Task {
            try await SettingsTransfer.syncInventory(client: client, guild: 42, requestedChannels: Set(1...500))
        }
        defer { release.finish(); inventory.cancel() }
        let deadline = ContinuousClock.now + .seconds(5)
        while await client.calls.count < 4, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        try #require(await client.calls.count == 4)
        let fallback = Task {
            try await Task.sleep(for: .seconds(3))
            release.finish()
        }
        defer { fallback.cancel() }
        let start = ContinuousClock.now
        inventory.cancel()
        await #expect(throws: CancellationError.self) { try await inventory.value }
        #expect(ContinuousClock.now - start < .seconds(2))
        release.finish()
        await inFlight.value
        #expect(await client.calls.count == 4)
    }

    @Test("An unresponsive Discord request stops inventory and marks unverified lookups unavailable", arguments: [false, true])
    func inventoryTimeout(guildList: Bool) async throws {
        let (blocked, release) = AsyncStream<Void>.makeStream()
        let inFlight = Task { for await _ in blocked {} }
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.listGuildRoles) where guildList:
                await inFlight.value
                return .init(json: "[]")
            case .api(.getChannel(let id)) where id.rawValue == "1":
                return .init(403)
            case .api(.getChannel(let id)):
                #expect(id.rawValue == "2")
                await inFlight.value
                return .init(json: #"{"id":"2","type":0,"guild_id":"42"}"#)
            default:
                return .init(json: "[]")
            }
        }
        let fallback = Task {
            try await Task.sleep(for: .seconds(3))
            release.finish()
        }
        defer { fallback.cancel(); release.finish() }
        let start = ContinuousClock.now
        let result = try await SettingsTransfer.syncInventory(client: client, guild: 42, requestedChannels: [1, 2, 3],
                                                               requestTimeout: .seconds(1))
        #expect(ContinuousClock.now - start < .seconds(2))
        release.finish()
        await inFlight.value
        #expect(await client.calls.count == (guildList ? 2 : 5))
        let earlier = try SettingsImport(Data("format = 1\nchannels = [1]".utf8))
        let pending = try SettingsImport(Data("format = 1\nchannels = [2,3]".utf8))
        #expect(throws: SyncInventory.Failure.unavailable) { try result.verify(pending) }
        if !guildList {
            #expect(throws: SyncInventory.Failure.refused) { try result.verify(earlier) }
        }
    }

    @Test func importRechecksUnlistedThreadsWithoutWideningTheAllowlist() async throws {
        let file = Data("format = 1\nchannel_mode = \"allow\"\nchannels = [81,82,83]\n".utf8)
        let lookup: [Response] = Array(inventory.dropLast()) + [
            .init(json: #"{"id":"81","type":11,"guild_id":"42","parent_id":"25"}"#),
            .init(404, json: #"{"code":10003,"message":"Unknown Channel"}"#),
            .init(json: #"{"id":"83","type":12,"guild_id":"99","parent_id":"26"}"#), .init()
        ]
        try await withTransfer(lookup + lookup, bytes: file) { commands, client, store in
            await commands.handle(try interaction("import"))
            let preview = try #require(await client.calls.last)
            let summary = try #require(try preview.json(as: Object.self)["content"] as? String)
            #expect(summary.contains("channels → [81]"))
            #expect(summary.contains("Unknown channel 82") && summary.contains("Unknown channel 83"))
            await commands.handle(try interaction(buttons(preview)[0]))
            let settings = try await store.settings(for: 42)
            #expect(settings.channelMode == .allow && settings.channels == [81])
            let calls = await client.calls
            #expect(calls.compactMap { call -> String? in
                if case .api(.getChannel(let id)) = call.request.endpoint { return id.rawValue }
                return nil
            } == ["81","82","83","81","82","83"])
        }
        for status in [403, 404, 503] {
            try await withTransfer(lookup + Array(inventory.dropLast()) + [.init(status), .init()], bytes: file) { commands, client, store in
                try await store.observe(42)
                try await store.updateSettings(for: 42) { $0.channelMode = .allow; $0.channels = [90] }
                await commands.handle(try interaction("import"))
                let id = try buttons(try #require(await client.calls.last))[0]
                await commands.handle(try interaction(id))
                let settings = try await store.settings(for: 42)
                #expect(settings.channelMode == .allow && settings.channels == [90])
                let response = try #require(await client.calls.last)
                #expect(try response.json(as: Object.self)["content"] as? String == "Could not verify channel 81. Nothing was saved.")
            }
        }
    }

    @Test func confirmationChecksTheOriginalChannelAndCurrentModerator() async throws {
        let file = Data("format = 1\ntallies = []\n".utf8)
        let confirm: [Response] = [.init(204), .init(json: "[]"), .init(json: "[]"), .init(json: "[]"), access(), .init()]
        try await withTransfer(inventory + callbacks + confirm + callbacks, bytes: file) { commands, client, store in
            await commands.handle(try interaction("import", permissions: modPermissions))
            let id = try buttons(try #require(await client.calls.last))[0]
            await commands.handle(try interaction(id, channel: "26", permissions: modPermissions))
            #expect(try await store.tallies(for: 42).all.count == 1)
            await commands.handle(try interaction(id, permissions: memberPermissions))
            let denied = try #require(await client.calls.last)
            #expect(try denied.json(as: Object.self)["content"] as? String == "Could not verify current import access. Nothing was saved. Start a new import if you still have access.")
            await commands.handle(try interaction(id, permissions: modPermissions))
            #expect(try await store.tallies(for: 42).all.count == 1)
        }
    }

    @Test func delegatedActivityImportUsesFreshCommandAndChannelAccess() async throws {
        let file = Data(#"{"ciabot_data":1,"pause":"forever"}"#.utf8)
        let role = #"{"type":1,"id":"71","permission":true}"#
        let user = #"{"type":2,"id":"51","permission":true}"#
        let denyUser = #"{"type":2,"id":"51","permission":false}"#
        let denyRole = #"{"type":1,"id":"71","permission":false}"#
        let denyEveryone = #"{"type":1,"id":"42","permission":false}"#
        let denyChannel = #"{"type":3,"id":"29","permission":false}"#
        let denyAllChannels = #"{"type":3,"id":"41","permission":false}"#
        let allowChannel = #"{"type":3,"id":"29","permission":true}"#
        let cases: [(String, StringBitField<Permission>, [String], Response, Bool)] = [
            ("Manage Messages", modPermissions, [], access(), true),
            ("grant removed", memberPermissions, ["71"], access(), false),
            ("role removed", memberPermissions, [], access(role), false),
            ("role override", memberPermissions, ["71"], access(role, app: denyEveryone), true),
            ("user override", memberPermissions, [], access(user), true),
            ("app grant alone", memberPermissions, ["71"], access(app: role), false),
            ("user deny", modPermissions, ["71"], access(role + "," + denyUser), false),
            ("role deny", modPermissions, ["71"], access(denyRole), false),
            ("app user deny", modPermissions, [], access(app: denyUser), false),
            ("thread parent deny", memberPermissions, ["71"], access(role, app: denyChannel), false),
            ("command channel deny", modPermissions, [], access(denyChannel, app: allowChannel), false),
            ("channel exception", memberPermissions, [], access(user + "," + allowChannel, app: denyAllChannels), true),
            ("permission query failed", modPermissions, [], .init(503), false),
        ]
        for (scenario, permissions, roles, current, allowed) in cases {
            try await withTransfer(callbacks + [.init(204), current, .init()], bytes: file) { commands, client, store in
                await commands.handle(try interaction("import", parent: "29", roles: ["71"], permissions: memberPermissions))
                let id = try buttons(try #require(await client.calls.last))[0]
                await commands.handle(try interaction(id, parent: "29", roles: roles, permissions: permissions))
                #expect(try await store.settings(for: 42).pausedForever == allowed, "\(scenario)")
                let requests = await client.calls
                try #require(requests.count == 5, "\(scenario)")
                guard case .api(.listGuildApplicationCommandPermissions(let app, let guild)) = requests[3].request.endpoint else {
                    Issue.record("Did not request command permissions for \(scenario)")
                    return
                }
                #expect(app.rawValue == "100" && guild.rawValue == "42")
            }
        }
    }

    @Test func missingComponentRightsFailClosed() async throws {
        let data = Data(#"{"ciabot_data":1,"pause":"forever"}"#.utf8)
        for rights: StringBitField<Permission>? in [nil, [.manageMessages, .viewChannel]] {
            try await withTransfer(callbacks + callbacks, bytes: data) { commands, client, store in
                await commands.handle(try interaction("import", permissions: modPermissions))
                let id = try buttons(try #require(await client.calls.last))[0]
                await commands.handle(try interaction(id, permissions: rights))
                #expect(try await !store.settings(for: 42).pausedForever)
            }
        }
    }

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
            try await store.setRaadsScore(0, for: 42, user: 5)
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
            try await store.setRaadsScore(240, for: 42, user: 5)
            try await store.setRaadsScore(80, for: 42, user: 6)

            let activityClient = RecordingDiscordClient(callbacks + callbacks)
            let startup = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_COMMAND_NAME": "fbi"])
            let activity = DiscordCommands(client: activityClient, settings: startup, store: store, download: { _ in data })
            await activity.handle(try interaction("import"))
            let activityPreview = try #require(await activityClient.calls.last)
            let content = try #require(try activityPreview.json(as: Object.self)["content"] as? String)
            #expect(content.contains("dossier") && content.contains("counts") && content.contains("RAADS-R scores"))
            #expect(try await store.raadsScore(for: 42, user: 5) == 240)
            let confirmActivity = try buttons(activityPreview)[0]
            await activity.handle(try interaction(confirmActivity))
            #expect(try await store.settings(for: 42).pausedForever)
            #expect(try await store.enlistedCount(for: 42) == 1)
            #expect(try await store.leaderboard("js", for: 42).entries.first?.userID == 5)
            #expect(try await store.raadsScore(for: 42, user: 5) == 0)
            #expect(try await store.raadsScore(for: 42, user: 6) == 80)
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
                #expect(content.contains("RAADS-R scores"))
                #expect(content.contains("activity") == (index == 5))
                let data = try #require(try JSONSerialization.jsonObject(with: Data(files[1].data.readableBytesView)) as? Object)
                #expect(data["pause"] as? String == "forever")
                #expect((data["raads"] as? [Object])?.isEmpty == true)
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

    @Test(arguments: [true, false])
    func uncertainImportCommitRequiresCheckingCurrentState(settingsFile: Bool) async throws {
        let database = try await LostCommitResponseDatabase()
        let file = Data((settingsFile ? "format = 1\nenabled = false\n" : #"{"ciabot_data":1,"pause":"forever"}"#).utf8)
        let requestAndConfirmation = settingsFile ? inventory + inventory : callbacks + callbacks
        try await withTransfer(requestAndConfirmation + callbacks, bytes: file, database: database, diagnostic: {
            #expect($0 == "Could not confirm a settings or activity transfer write.")
        }) { commands, client, store in
            await commands.handle(try interaction("import"))
            let id = try buttons(try #require(await client.calls.last))[0]
            await database.loseResponse(writing: true)
            await commands.handle(try interaction(id))
            let edit = try #require(await client.calls.last).json(as: Object.self)
            #expect(edit["content"] as? String == "The change may have been saved. Check the current state before retrying.")
            #expect(edit["components"] == nil)

            let settings = try await store.settings(for: 42)
            #expect(settings.enabled == !settingsFile && settings.pausedForever == !settingsFile)
            await commands.handle(try interaction(id))
            let duplicate = try #require(await client.calls.last).json(as: Object.self)
            #expect((duplicate["content"] as? String)?.contains("was already used") == true)
            #expect(await database.writeCount == 2)
        }
    }

    @Test(arguments: [false, true])
    func uncertainGuildObservationStopsImportBeforeDownload(existingGuild: Bool) async throws {
        let database = try await LostCommitResponseDatabase()
        let bytes = Data(#"{"ciabot_data":1,"pause":"forever"}"#.utf8)
        try await withTransfer(callbacks, bytes: bytes, database: database, expectDownload: false, diagnostic: {
            #expect($0 == "Could not confirm server settings before processing a transfer.")
        }) { commands, client, store in
            if existingGuild { try await store.observe(42) }
            let priorWrites = await database.writeCount
            await database.loseResponse(writing: true)
            await commands.handle(try interaction("import"))
            let calls = await client.calls
            try #require(calls.count == 2)
            let edit = try calls[1].json(as: Object.self)
            #expect(edit["content"] as? String == "Could not verify server settings. Please try again later.")
            #expect(edit["components"] == nil)
            #expect(try await !store.settings(for: 42).pausedForever)
            #expect(await database.writeCount == priorWrites + 1)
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
