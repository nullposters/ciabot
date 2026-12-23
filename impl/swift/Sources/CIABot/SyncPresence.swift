import CIABotCore
import DiscordBM
import Foundation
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

/// DiscordBM 1.16.2's event stream omits transport closes. Its logger observes
/// closes and decoded HELLOs in socket order, before intake can inspect them.
struct GatewayCloseMonitor: LogHandler {
    enum Notice: Sendable {
        case hello(manager: UInt)
        case closed(manager: UInt, intentsRefused: Bool)
    }

    let observe: @Sendable (Notice) -> Void
    var logLevel: Logger.Level = .debug
    var metadata: Logger.Metadata = [:]
    subscript(metadataKey key: String) -> Logger.Metadata.Value? {
        get { metadata[key] }
        set { metadata[key] = newValue }
    }

    static func run(manager: UInt, closes: AsyncStream<GatewayConnection.Close>?,
                    disconnected: @escaping @Sendable () async -> Void,
                    intake: @escaping @Sendable () async throws -> Void) async throws -> Bool {
        try await withThrowingTaskGroup(of: Bool.self) { group in
            group.addTask {
                try await intake()
                return false
            }
            if let closes {
                group.addTask {
                    for await close in closes where close.manager == manager {
                        await disconnected()
                        if close.intentsRefused { return true }
                    }
                    return false
                }
            }
            defer { group.cancelAll() }
            return try await group.next() ?? false
        }
    }

    func log(event: LogEvent) {
        guard let raw = metadata["gateway-id"]?.description, let manager = UInt(raw) else { return }
        switch (event.level, event.message.description) {
        case (.debug, "Decoded event"):
            let opcode = event.metadata?["opcode"]?.description
            if opcode == Gateway.Opcode.hello.description {
                observe(.hello(manager: manager))
            } else if opcode == Gateway.Opcode.reconnect.description || opcode == Gateway.Opcode.invalidSession.description {
                observe(.closed(manager: manager, intentsRefused: false))
            }
        case (.debug, "Too many unsuccessful pings. Will try to reconnect"), (.debug, "Will disconnect"):
            observe(.closed(manager: manager, intentsRefused: false))
        case (.debug, "Received connection close notification. Will try to reconnect"),
             (.warning, "Received connection close notification. Will try to reconnect"):
            let refused = event.level == .warning && event.metadata?["code"]?.description
                == String(describing: GatewayCloseCode.disallowedIntents)
            observe(.closed(manager: manager, intentsRefused: refused))
        default: break
        }
    }
}

/// Gate REST delivery as soon as the gateway reports a loss, while the close
/// listener asynchronously cancels the delivery task. A HELLO buffered before a
/// close can only authorize its own transport's READY or RESUMED.
final class GatewayConnection: @unchecked Sendable {
    typealias IsCurrent = @Sendable () -> Bool

    struct Close: Sendable {
        let manager: UInt
        let intentsRefused: Bool
    }

    let closes: AsyncStream<Close>
    private let signal: AsyncStream<Close>.Continuation
    private let lock = NSLock()
    private var manager: UInt?
    private var generation: UInt64 = 0
    private var helloGenerations: [UInt64] = []

    init() { (closes, signal) = AsyncStream.makeStream() }

    func watch(manager: UInt) {
        lock.withLock {
            self.manager = manager
            generation &+= 1
            helloGenerations.removeAll()
        }
    }

    func observe(_ notice: GatewayCloseMonitor.Notice) {
        lock.withLock {
            switch notice {
            case .hello(let source) where source == manager:
                generation &+= 1
                helloGenerations.append(generation)
            case .closed(let source, let intentsRefused) where source == manager:
                generation &+= 1
                signal.yield(.init(manager: source, intentsRefused: intentsRefused))
            default: break
            }
        }
    }

    func receiveHello() -> IsCurrent? {
        lock.withLock {
            guard !helloGenerations.isEmpty else { return nil }
            let observed = helloGenerations.removeFirst()
            return { [self] in lock.withLock { generation == observed } }
        }
    }
}
