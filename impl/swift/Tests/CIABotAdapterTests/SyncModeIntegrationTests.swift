import CIABotCore
import DiscordBM
import Foundation
import Testing
@testable import CIABot

/// The role poll reads the newest messages. The state reader starts at the head and asks for later messages.
private actor ModeChannel {
    let state = TestSyncChannel()
    private let head = Int(SyncRoleProtocol.firstID(at: Date()))
    private(set) var claims: [Data] = []
    private(set) var rolePolls = 0
    private(set) var stateFetches: [Int] = []
    static let peerScore = Data(#"{"ciabot_sync":1,"server":"2","events":[{"type":"raads","user":"51","score":81}]}"#.utf8)

    func respond(_ call: RecordingDiscordClient.Call) async throws -> RecordingDiscordClient.Reply {
        switch call.request.endpoint {
        case .api(.createMessage) where call.files.first?.filename == SyncRoleProtocol.filename:
            let file = try #require(call.files.first)
            claims.append(Data(file.data.readableBytesView))
            return .init(200, json: historyMessage(head, author: 3, filename: SyncRoleProtocol.filename))
        case .api(.listMessages):
            let after = call.request.queries.first { $0.0 == "after" }?.1.flatMap(Int.init)
            let limit = call.request.queries.first { $0.0 == "limit" }?.1
            if after == nil && limit == "100" {
                rolePolls += 1
                // A valid, recent state post from a trusted peer. Even a faulty role reader cannot use the network.
                let statePost = historyMessage(head + 1).replacingOccurrences(of: "cdn.discordapp.com", with: "sync.invalid")
                return .init(200, json: "[\(statePost)]")
            }
            if let after, after < 12 {
                // The role attachment cannot enter the state download or advance a role lease.
                let page = [(11, "sync.json"), (12, "roles.json")].filter { $0.0 > after }.reversed()
                    .map { historyMessage($0.0, filename: $0.1) }
                return .init(200, json: "[" + page.joined(separator: ",") + "]")
            }
        default: break
        }
        return try await state.respond(call)
    }

    func download(_ address: String, maxBytes: Int) async throws -> Data {
        let id = try #require(address.split(separator: "/").last.flatMap { Int($0) })
        stateFetches.append(id)
        if id == 11 { return Self.peerScore }
        return try await state.download(address, limit: maxBytes)
    }
}

private final class ObserverMessages: @unchecked Sendable {
    private let lock = NSLock()
    private var entries: [String] = []

    func record(_ value: String) { lock.withLock { entries.append(value) } }
    func contains(_ value: String) -> Bool { lock.withLock { entries.contains(value) } }
}

@Suite struct SyncIntegrationTestsModes {
    enum Configuration: CaseIterable {
        case inferredObserver, explicitRoles, inferredState, explicitState, passiveBoth, activeBoth

        var hasState: Bool { self != .inferredObserver && self != .explicitRoles }
        var hasRoles: Bool { self != .inferredState && self != .explicitState }

        func settings(expectedGuild: String = "2") throws -> StartupSettings {
            var env = ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:", "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"]
            switch self {
            case .explicitRoles: env["CIABOT_SYNC_MODE"] = "roles"
            case .explicitState: env["CIABOT_SYNC_MODE"] = "state"
            case .activeBoth, .passiveBoth: env["CIABOT_SYNC_MODE"] = "both"
            default: break
            }
            if hasRoles {
                env["CIABOT_SYNC_ROLE_GUILD"] = expectedGuild
                env["CIABOT_SYNC_ROLES"] = self == .explicitRoles ? "video" : "none"
            }
            if self == .passiveBoth || self == .inferredObserver { env["CIABOT_SYNC_ACT"] = "false" }
            return try StartupSettings(environment: env)
        }
    }

    private func session(_ settings: StartupSettings, store: GuildStore, channel: ModeChannel,
                         client: RecordingDiscordClient, log: ObserverMessages) -> DiscordSync {
        let observer = settings.syncRoles.map {
            DiscordSyncRoles(client: client, settings: $0, bot: 3, diagnostic: log.record)
        }
        return DiscordSync(client: client, store: store, settings: settings, bot: 3, handshake: { guild in
            observer.map { roles in Task { await roles.run(validatedGuild: guild) } }
        }, download: channel.download, sleep: { try await Task.sleep(for: .seconds(60)) }, diagnostic: log.record)
    }

    @Test(arguments: Configuration.allCases)
    func replicationAndAnnouncements(_ configuration: Configuration) async throws {
        let settings = try configuration.settings()
        let store = try await GuildStore.open(settings: settings)
        _ = try await store.observe(2)
        let channel = ModeChannel(), client = RecordingDiscordClient(responder: channel.respond), log = ObserverMessages()
        let sync = session(settings, store: store, channel: channel, client: client, log: log)
        do {
            let active = await sync.ready()
            #expect(active == (configuration.hasState ? 2 : nil))
            try await store.setRaadsScore(72, for: 2, user: 50)
            // A moderator push services queued local writes and reads through its own receipt.
            let pushed = try await sync.push(guild: 2)
            #expect(pushed == configuration.hasState)
            let score = try await store.raadsScore(for: 2, user: 51)
            #expect(score == (configuration.hasState ? 81 : nil))
            let downloads = await channel.stateFetches
            #expect(downloads.contains(11) == configuration.hasState)
            #expect(!downloads.contains(12))
            let stateUploads = await channel.state.uploads
            if configuration.hasState {
                let first = try #require(stateUploads.first)
                let body = try #require(try JSONSerialization.jsonObject(with: first) as? [String: Any])
                let event = try #require((body["events"] as? [[String: Any]])?.first)
                #expect(event["type"] as? String == "raads" && event["user"] as? String == "50")
                #expect(stateUploads.count == 2)
            } else {
                #expect(stateUploads.isEmpty)
                let cursor = try await store.syncCursor(guild: 2, channel: 1)
                #expect(cursor == nil)
            }
            if configuration.hasRoles {
                let owner = configuration == .explicitRoles ? "3" : "unclaimed"
                let resolved = "Sync roles: resolved video=\(owner) dossiers=unclaimed."
                let deadline = ContinuousClock.now + .seconds(5)
                while !log.contains(resolved), ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
                #expect(log.contains(resolved))
                let claims = await channel.claims
                let announcement = try #require(claims.first)
                #expect(claims.count == 1)
                #expect(SyncRoleProtocol.decode(announcement, guild: 2, channel: 1) == (configuration == .explicitRoles ? [.video] : []))
                #expect(await channel.rolePolls == 1)
                _ = await sync.gatewayUpdate(.resumed)?.value
                while await channel.rolePolls < 2, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
                #expect(await channel.rolePolls == 2)
                #expect(await channel.claims.count == 1)
            } else {
                #expect(await channel.claims.isEmpty)
                #expect(await channel.rolePolls == 0)
            }
            let presence = SyncPresence.advertised(settings.syncState)
            if let state = settings.syncState {
                #expect(presence?.status == (configuration == .passiveBoth ? .afk : .online))
                #expect(SyncElection.winner(message: 101, bot: 3, act: state.act, onlinePeers: []) ==
                        (configuration == .passiveBoth ? nil : 3))
            } else { #expect(presence == nil) }
        } catch {
            await sync.shutdown()
            try? await store.close()
            throw error
        }
        await sync.shutdown()
        try await store.close()
    }

    @Test func wrongGuildDisablesBothUntilRestart() async throws {
        let settings = try Configuration.passiveBoth.settings(expectedGuild: "22")
        let store = try await GuildStore.open(settings: settings)
        let channel = ModeChannel(), client = RecordingDiscordClient(responder: channel.respond), log = ObserverMessages()
        let sync = session(settings, store: store, channel: channel, client: client, log: log)
        #expect(await sync.ready() == nil)
        #expect(await sync.ready() == nil)
        #expect(try await sync.push(guild: 2) == false)
        #expect(log.contains("Sync is disabled. The sync channel belongs to a different server."))
        #expect(await client.calls.count == 1)
        #expect(await channel.claims.isEmpty)
        #expect(await channel.stateFetches.isEmpty)
        await sync.shutdown()
        try await store.close()
    }
}
