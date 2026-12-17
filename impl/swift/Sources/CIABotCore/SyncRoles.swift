import Foundation

package enum SyncRole: String, Codable, CaseIterable, Sendable {
    case dossiers
    case video
}

package struct SyncRoleSettings: Sendable {
    package let guild: UInt64
    package let channel: UInt64
    package let peers: Set<UInt64>
    package let roles: [SyncRole]

    package static func read(_ environment: [String: String]) throws(StartupSettings.ValidationError) -> Self? {
        func value(_ name: String) -> String {
            (environment[name] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        }
        let guild = value("CIABOT_SYNC_ROLE_GUILD")
        let roleNames = value("CIABOT_SYNC_ROLES")
        guard !guild.isEmpty || !roleNames.isEmpty else { return nil }
        func id(_ value: String) -> UInt64? {
            let digits = value.trimmingCharacters(in: .whitespacesAndNewlines)
            guard digits.wholeMatch(of: #/[0-9]+/#) != nil,
                  let number = Int64(digits), number > 0 else { return nil }
            return UInt64(number)
        }
        let peerFields = value("CIABOT_SYNC_PEERS").components(separatedBy: ",")
        let peers = peerFields.compactMap(id)
        guard let guildID = id(guild), let channel = id(value("CIABOT_SYNC_CHANNEL")),
              peers.count == peerFields.count, peers.count <= 25, !roleNames.isEmpty else {
            throw .invalidSyncRoleScope
        }

        let roles: [SyncRole]
        if roleNames == "none" {
            roles = []
        } else {
            let names = roleNames.components(separatedBy: ",")
            roles = names.compactMap { SyncRole(rawValue: $0.trimmingCharacters(in: .whitespacesAndNewlines)) }
            guard roles.count == names.count, Set(roles).count == names.count else { throw .invalidSyncRoles }
        }
        return Self(guild: guildID, channel: channel, peers: Set(peers), roles: roles.sorted { $0.rawValue < $1.rawValue })
    }
}

package enum SyncRoleProtocol {
    package static let filename = "roles.json"
    package static let maxBytes = 1024
    package static let lease: TimeInterval = 600
    package static let refresh: TimeInterval = 300
    package static let poll: Duration = .seconds(30)
    private static let discordEpoch = 1_420_070_400_000.0

    private struct Announcement: Codable {
        var ciabot_roles: Int
        var server: String
        var channel: String
        var roles: [SyncRole]
    }

    package static func encode(guild: UInt64, channel: UInt64, roles: [SyncRole]) throws -> Data {
        try JSONEncoder().encode(Announcement(ciabot_roles: 1, server: String(guild), channel: String(channel), roles: roles))
    }

    package static func decode(_ data: Data, guild: UInt64, channel: UInt64) -> [SyncRole]? {
        guard data.count <= maxBytes, String(data: data, encoding: .utf8) != nil,
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let version = json["ciabot_roles"] as? NSNumber,
              ["i", "q", "s", "l", "I", "Q", "S", "L"].contains(String(cString: version.objCType)),
              version.intValue == 1,
              let announcement = try? JSONDecoder().decode(Announcement.self, from: data),
              announcement.server == String(guild), announcement.channel == String(channel),
              Set(announcement.roles).count == announcement.roles.count else { return nil }
        return announcement.roles
    }

    package static func timestamp(of message: UInt64) -> Date {
        Date(timeIntervalSince1970: (Double(message >> 22) + discordEpoch) / 1000)
    }

    package static func firstID(at date: Date) -> UInt64 {
        UInt64(max(0, (date.timeIntervalSince1970 * 1000).rounded(.down) - discordEpoch)) << 22
    }
}

package struct SyncRoleRegistry {
    private var claims: [UInt64: (message: UInt64, roles: [SyncRole])] = [:]

    package init() {}

    package mutating func observe(author: UInt64, message: UInt64, roles: [SyncRole]) {
        if let existing = claims[author], existing.message >= message { return }
        claims[author] = (message, roles)
    }

    package func owners(at now: Date) -> [SyncRole: UInt64] {
        var result: [SyncRole: UInt64] = [:]
        for (author, claim) in claims where SyncRoleProtocol.timestamp(of: claim.message) > now - SyncRoleProtocol.lease {
            for role in claim.roles {
                result[role] = min(result[role] ?? author, author)
            }
        }
        return result
    }
}
