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
        func id(_ value: String?) -> UInt64? {
            guard let digits = value?.trimmingCharacters(in: .whitespacesAndNewlines),
                  digits.wholeMatch(of: #/[0-9]+/#) != nil, let number = UInt64(digits), number > 0 else { return nil }
            return number
        }
        guard let channel = id(env[channelKey]) else { throw .invalidSyncVariable(channelKey) }
        let fields = (env[peersKey] ?? "").components(separatedBy: ",")
        let peers = fields.compactMap(id)
        guard peers.count == fields.count && (1...25).contains(peers.count) else { throw .invalidSyncVariable(peersKey) }

        let act: Bool
        switch env["CIABOT_SYNC_ACT"]?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case nil, "true": act = true
        case "false": act = false
        default: throw .invalidSyncVariable("CIABOT_SYNC_ACT")
        }
        let roles: SyncRoleSettings?
        if mode == .state {
            roles = nil
        } else {
            guard id(env[guildKey]) != nil else { throw .invalidSyncVariable(guildKey) }
            guard !(env[rolesKey] ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                throw .invalidSyncVariable(rolesKey)
            }
            roles = try SyncRoleSettings.read(env)
        }
        let state = mode == .roles ? nil : SyncStateSettings(channel: channel, peers: Set(peers), act: act,
                                                              expectedGuild: roles?.guild)
        return (state, roles)
    }
}
