import Foundation

package struct SyncStateSettings: Sendable {
    package let channel: UInt64
    package let peers: Set<UInt64>
    package let act: Bool
    package let expectedGuild: UInt64?
}

enum SyncSettings {
    private enum Mode: String { case roles, state, both }

    static func resolve(_ env: [String: String]) throws(StartupSettings.ValidationError)
        -> (SyncStateSettings?, SyncRoleSettings?) {
        let channelKey = "CIABOT_SYNC_CHANNEL", peersKey = "CIABOT_SYNC_PEERS"
        let guildKey = "CIABOT_SYNC_ROLE_GUILD", rolesKey = "CIABOT_SYNC_ROLES"
        let hasRoleFields = env[guildKey] != nil || env[rolesKey] != nil
        let mode: Mode
        if let explicit = env["CIABOT_SYNC_MODE"] {
            guard let parsed = Mode(rawValue: explicit.trimmingCharacters(in: .whitespacesAndNewlines)) else {
                throw .invalidSyncVariable("CIABOT_SYNC_MODE")
            }
            mode = parsed
        } else if hasRoleFields {
            mode = .roles
        } else if env[channelKey] != nil || env[peersKey] != nil {
            mode = .state
        } else {
            return (nil, nil)
        }

        if mode == .state && hasRoleFields {
            throw .invalidSyncVariable(env[guildKey] != nil ? guildKey : rolesKey)
        }
        // Keep the observer's original scope error for incomplete #202 environments.
        if mode != .state && (env[channelKey] == nil || env[peersKey] == nil) { throw .invalidSyncRoleScope }
        let act: Bool
        switch env["CIABOT_SYNC_ACT"]?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case nil, "true": act = true
        case "false": act = false
        default: throw .invalidSyncVariable("CIABOT_SYNC_ACT")
        }
        if mode == .state {
            let (channel, peers) = try channelAndPeers(env)
            return (SyncStateSettings(channel: channel, peers: peers, act: act, expectedGuild: nil), nil)
        }
        guard let roles = try SyncRoleSettings.read(env) else { throw .invalidSyncRoleScope }
        let state = mode == .both ? SyncStateSettings(channel: roles.channel, peers: roles.peers, act: act,
                                                       expectedGuild: roles.guild) : nil
        return (state, roles)
    }

    static func id(_ value: String?) -> UInt64? {
        guard let digits = value?.trimmingCharacters(in: .whitespacesAndNewlines),
              digits.wholeMatch(of: #/[0-9]+/#) != nil, let id = UInt64(digits), id > 0 else { return nil }
        return id
    }

    static func channelAndPeers(_ env: [String: String]) throws(StartupSettings.ValidationError) -> (UInt64, Set<UInt64>) {
        guard let channel = id(env["CIABOT_SYNC_CHANNEL"]) else { throw .invalidSyncVariable("CIABOT_SYNC_CHANNEL") }
        let fields = (env["CIABOT_SYNC_PEERS"] ?? "").components(separatedBy: ",")
        let peers = fields.compactMap(id)
        guard (1...25).contains(fields.count), peers.count == fields.count else { throw .invalidSyncVariable("CIABOT_SYNC_PEERS") }
        return (channel, Set(peers))
    }
}
