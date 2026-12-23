import CIABotCore
import DiscordBM
import Foundation
import Testing

@testable import CIABot

@Suite struct SyncInteractionTests {
    enum Validation: CaseIterable { case permitted, refused, disconnected }

    @Test(arguments: Validation.allCases)
    func deletionsDuringPrivacyChecks(validation: Validation) async throws {
        let (membership, finishMembership) = AsyncStream<Void>.makeStream()
        let (head, finishHead) = AsyncStream<Void>.makeStream()
        defer { finishMembership.finish(); finishHead.finish() }
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.getGuildMember):
                for await _ in membership {}
                if validation == .refused { return .init(403) }
            case .api(.listMessages) where call.request.queries.contains(where: { $0.0 == "limit" && $0.1 == "1" }):
                for await _ in head {}
            case .api(.createInteractionResponse): return .init(204)
            case .api(.updateOriginalInteractionResponse): return .init()
            default: break
            }
            return try await channel.respond(call)
        }
        let settings = try Self.settings()
        let store = try await GuildStore.open(settings: settings)
        try await store.observe(2)
        try await store.observe(4)
        try await store.updateSettings(for: 2) { $0.dossiersEnabled = true }
        try #require(try await store.enlist(for: 2, user: 51, at: Date()) { _ in true })
        try await store.setRaadsScore(97, for: 2, user: 51)
        try await store.setRaadsScore(97, for: 4, user: 51)
        let sync = Self.sync(client: client, store: store, settings: settings, channel: channel)
        let commands = DiscordCommands(client: client, settings: settings, store: store)
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }) { _, _, _ in }
        try await gateway.handle(.ready(Self.ready()))
        try #require(await Self.waitUntil {
            await client.calls.contains { if case .api(.getGuildMember) = $0.request.endpoint { true } else { false } }
        })

        let dossier = try Self.forget("dossier", id: 201, guild: 2)
        let score = try Self.forget("raads", id: 202, guild: 2)
        let dossierTask = Task { try await gateway.handle(.interactionCreate(dossier)) }
        let scoreTask = Task { try await gateway.handle(.interactionCreate(score)) }
        let otherScore = try Self.forget("raads", id: 203, guild: 4)
        let otherTask = Task { try await gateway.handle(.interactionCreate(otherScore)) }
        defer { dossierTask.cancel(); scoreTask.cancel(); otherTask.cancel() }
        try #require(await Self.waitUntil {
            let acknowledgements = await Self.acknowledgements(client).count
            let replies = await Self.replies(client).count
            return acknowledgements == 3 && replies == 1
        })
        for acknowledgement in await Self.acknowledgements(client) {
            let payload = try acknowledgement.json(as: [String: Any].self)
            #expect(payload["type"] as? Int == 5)
            #expect((payload["data"] as? [String: Any])?["flags"] as? Int == 64)
        }
        #expect(try await store.raadsScore(for: 4, user: 51) == nil)
        #expect(try await store.raadsScore(for: 2, user: 51) == 97)
        #expect(try await store.enlistment(for: 2, user: 51) != nil)

        if validation == .disconnected { await gateway.socketClosed() }
        if validation != .disconnected { finishMembership.finish() }
        try #require(await Self.waitUntil { await Self.replies(client).count == 3 })
        try await dossierTask.value
        try await scoreTask.value
        try await otherTask.value
        finishMembership.finish()
        #expect(try await store.raadsScore(for: 2, user: 51) == (validation == .disconnected ? 97 : nil))
        #expect((try await store.enlistment(for: 2, user: 51) != nil) == (validation == .disconnected))
        #expect(await channel.uploads.isEmpty)
        finishHead.finish()
        if validation == .permitted {
            try #require(await Self.waitUntil { await channel.uploads.count == 1 })
            let expected = Data(#"{"ciabot_sync":1,"events":[{"enlisted":null,"type":"dossier","user":"51"},{"score":null,"type":"raads","user":"51"}],"server":"2"}"#.utf8)
            #expect(await channel.uploads == [expected])
        }
        await sync.shutdown()
        try await store.close()
    }

    @Test(arguments: [false, true])
    func importConfirmationWaitsForCapture(interrupted: Bool) async throws {
        let (membership, release) = AsyncStream<Void>.makeStream()
        defer { release.finish() }
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.getGuildMember): for await _ in membership {}
            case .api(.createInteractionResponse): return .init(204)
            case .api(.updateOriginalInteractionResponse): return .init()
            default: break
            }
            return try await channel.respond(call)
        }
        let settings = try Self.settings()
        let store = try await GuildStore.open(settings: settings)
        let sync = Self.sync(client: client, store: store, settings: settings, channel: channel)
        let commands = DiscordCommands(client: client, settings: settings, store: store, download: { _ in
            Data(#"{"ciabot_data":1,"pause":"forever"}"#.utf8)
        })
        let gateway = GatewayEvents(client: client, botID: 3, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: { _ in }) { _, _, _ in }
        // Mint the preview before opening the gateway so the test exercises confirmation independently.
        let preview = try Self.interaction(id: 201, guild: 2, data: [
            "id": "95", "name": "cia-admin", "type": 1,
            "options": [["name": "import", "type": 1, "options": [["name": "file", "type": 11, "value": "810"]]]],
            "resolved": ["attachments": ["810": ["id": "810", "filename": "data.json", "size": 1,
                                                     "url": "https://cdn.discordapp.com/attachments/example", "proxy_url": "unused"]]],
        ])
        await commands.handle(preview)
        let reply = try #require(await Self.replies(client).first)
        let rows = try #require(try reply.json(as: [String: Any].self)["components"] as? [[String: Any]])
        let buttons = try #require(rows.first?["components"] as? [[String: Any]])
        let token = try #require(buttons.first?["custom_id"] as? String)
        let button: [String: Any] = ["component_type": 2, "custom_id": token]
        let confirm = try Self.interaction(id: 202, guild: 2, type: 3, data: button)

        try await gateway.handle(.ready(Self.ready()))
        try #require(await Self.waitUntil {
            await client.calls.contains { if case .api(.getGuildMember) = $0.request.endpoint { true } else { false } }
        })
        let firstConfirmation = Task { try await gateway.handle(.interactionCreate(confirm)) }
        defer { firstConfirmation.cancel() }
        try #require(await Self.waitUntil { await Self.acknowledgements(client).count == 2 })
        #expect(try await !store.settings(for: 2).pausedForever)

        let confirmation: Task<Void, any Error>
        if interrupted {
            await gateway.socketClosed()
            try #require(await Self.waitUntil { await Self.replies(client).count == 2 })
            try await firstConfirmation.value
            #expect(try await !store.settings(for: 2).pausedForever)
            try await gateway.handle(.resumed)
            let retry = try Self.interaction(id: 203, guild: 2, type: 3, data: button)
            confirmation = Task { try await gateway.handle(.interactionCreate(retry)) }
        } else {
            confirmation = firstConfirmation
        }
        defer { confirmation.cancel() }
        release.finish()
        try #require(await Self.waitUntil { await Self.replies(client).count == (interrupted ? 3 : 2) })
        try await confirmation.value
        #expect(try await store.settings(for: 2).pausedForever)
        // The worker may read history before the newly released confirmation commits.
        try #require(await Self.waitUntil {
            await sync.notify()
            return await channel.uploads.count == 1
        })
        let expected = Data(#"{"ciabot_sync":1,"events":[{"pause":"forever","type":"pause"}],"server":"2"}"#.utf8)
        #expect(await channel.uploads == [expected])
        await sync.shutdown()
        try await store.close()
    }

    private static func settings() throws -> StartupSettings {
        try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_DEV_GUILD_ID": "2",
                                         "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
    }

    private static func sync(client: RecordingDiscordClient, store: GuildStore, settings: StartupSettings,
                             channel: TestSyncChannel) -> DiscordSync {
        DiscordSync(client: client, store: store, settings: settings, bot: 3, download: channel.download,
                    sleep: { try await Task.sleep(for: .seconds(60)) }, diagnostic: { _ in })
    }

    private static func ready() throws -> Gateway.Ready {
        try JSONDecoder().decode(Gateway.Ready.self, from: Data(#"{"v":10,"user":{"id":"3","username":"bot","discriminator":"0"},"guilds":[],"session_id":"new","application":{"id":"100"}}"#.utf8))
    }

    private static func forget(_ group: String, id: Int, guild: Int) throws -> Interaction {
        try interaction(id: id, guild: guild, data: [
            "id": "150", "name": "cia", "type": 1,
            "options": [["name": group, "type": 2, "options": [["name": "forget", "type": 1]]]],
        ])
    }

    private static func interaction(id: Int, guild: Int, type: Int = 2, data: [String: Any]) throws -> Interaction {
        try JSONDecoder().decode(Interaction.self, from: JSONSerialization.data(withJSONObject: [
            "id": String(id), "application_id": "100", "guild_id": String(guild), "type": type,
            "member": ["roles": [], "user": ["id": "51", "username": "test", "discriminator": "0"], "permissions": "8"],
            "channel": ["id": "25", "type": 0], "data": data, "token": "dummy", "version": 1, "entitlements": [],
        ]))
    }

    private static func acknowledgements(_ client: RecordingDiscordClient) async -> [RecordingDiscordClient.Call] {
        await client.calls.filter { if case .api(.createInteractionResponse) = $0.request.endpoint { true } else { false } }
    }

    private static func replies(_ client: RecordingDiscordClient) async -> [RecordingDiscordClient.Call] {
        await client.calls.filter { if case .api(.updateOriginalInteractionResponse) = $0.request.endpoint { true } else { false } }
    }

    private static func waitUntil(_ condition: () async -> Bool) async -> Bool {
        let deadline = ContinuousClock.now + .seconds(3)
        while ContinuousClock.now < deadline {
            if await condition() { return true }
            try? await Task.sleep(for: .milliseconds(5))
        }
        return false
    }
}
