import CIABotCore
import DiscordBM
import Logging

/// Discord sends guild-scoped presence for members. Track the observation so a REST
/// response about an earlier membership cannot erase fresh presence after a rejoin.
struct SyncPresence {
    let peers: Set<UInt64>
    private var online: [GuildSnowflake: [UInt64: UInt64]] = [:]
    private var version: UInt64 = 0
    private(set) var enabled = true

    init(peers: Set<UInt64>) { self.peers = peers }

    mutating func refused() {
        enabled = false
        online.removeAll()
    }

    func observations(in guild: GuildSnowflake) -> [UInt64: UInt64] { online[guild] ?? [:] }

    func onlinePeers(in guild: GuildSnowflake) -> Set<UInt64> { Set(observations(in: guild).keys) }

    mutating func removeDepartedPeer(_ id: UInt64, from guild: GuildSnowflake, observation: UInt64) {
        guard online[guild]?[id] == observation else { return }
        online[guild]?.removeValue(forKey: id)
    }

    mutating func observe(_ payload: Gateway.Event.Payload) {
        guard enabled else { return }
        switch payload {
        case .ready:
            online.removeAll()
        case .guildDelete(let guild):
            online.removeValue(forKey: guild.id)
        case .guildCreate(let guild):
            online.removeValue(forKey: guild.id)
            for presence in guild.presences {
                update(guild.id, presence.user?.id, presence.status)
            }
        case .guildMembersChunk(let chunk):
            for presence in chunk.presences ?? [] {
                update(chunk.guild_id, presence.user?.id, presence.status)
            }
        case .guildMemberRemove(let member):
            update(member.guild_id, member.user.id, .offline)
        case .presenceUpdate(let presence):
            update(presence.guild_id, presence.user.id, presence.status)
        default: break
        }
    }

    private mutating func update(_ guild: GuildSnowflake, _ user: UserSnowflake?, _ status: Gateway.Status?) {
        guard let user, let id = UInt64(user.rawValue), peers.contains(id) else { return }
        if status == .online {
            version &+= 1
            online[guild, default: [:]][id] = version
        } else {
            online[guild]?.removeValue(forKey: id)
        }
    }

    static func intents(requestPresence: Bool) -> [Gateway.Intent] {
        let required: [Gateway.Intent] = [.guilds, .guildMessages, .messageContent]
        return requestPresence ? required + [.guildPresences] : required
    }

    static func advertised(_ state: SyncStateSettings?) -> Gateway.Identify.Presence? {
        state.map { .init(activities: [], status: $0.act ? .online : .afk, afk: false) }
    }
}

/// DiscordBM 1.16.2 leaves events and eventFailures open on fatal websocket closes.
/// BotGatewayManager.onClose emits this structured warning *after* verifying the
/// connection ID. The gateway ID lets the supervisor ignore superseded managers.
struct GatewayCloseMonitor: LogHandler {
    let closed: @Sendable (UInt) -> Void
    var logLevel: Logger.Level = .warning
    var metadata: Logger.Metadata = [:]
    subscript(metadataKey key: String) -> Logger.Metadata.Value? {
        get { metadata[key] }
        set { metadata[key] = newValue }
    }

    static func run(manager: UInt, refusals: AsyncStream<UInt>?,
                    intake: @escaping @Sendable () async throws -> Void) async throws -> Bool {
        try await withThrowingTaskGroup(of: Bool.self) { group in
            group.addTask {
                try await intake()
                return false
            }
            if let refusals {
                group.addTask {
                    for await closed in refusals where closed == manager { return true }
                    return false
                }
            }
            defer { group.cancelAll() }
            return try await group.next() ?? false
        }
    }

    func log(event: LogEvent) {
        guard event.level == .warning, event.message.description == "Received connection close notification. Will try to reconnect",
              event.metadata?["code"]?.description == String(describing: GatewayCloseCode.disallowedIntents),
              let raw = metadata["gateway-id"]?.description, let manager = UInt(raw) else { return }
        closed(manager)
    }
}
