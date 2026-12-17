import Foundation

package struct StartupSettings: CustomStringConvertible {
    package enum ValidationError: Error, Equatable, CustomStringConvertible {
        case missingToken
        case invalidDevGuildID
        case invalidCommandName
        case reservedCommandName
        case invalidRaadsURL
        case invalidSyncRoleScope
        case invalidSyncRoles
        case invalidSyncVariable(String)

        package var description: String {
            switch self {
            case .missingToken:
                "Set DISCORD_TOKEN to a nonblank bot token."
            case .invalidDevGuildID:
                "CIABOT_DEV_GUILD_ID must be a nonzero Discord server ID."
            case .invalidCommandName:
                "CIABOT_COMMAND_NAME must be 1 to 26 characters using a-z, 0-9, hyphens or underscores."
            case .reservedCommandName:
                "Choose a different CIABOT_COMMAND_NAME. The names tally and leaderboard are reserved."
            case .invalidSyncVariable(let name):
                "Invalid or missing \(name) for the selected sync mode."
            case .invalidSyncRoleScope:
                "Set CIABOT_SYNC_ROLE_GUILD and CIABOT_SYNC_ROLES with a valid CIABOT_SYNC_CHANNEL and CIABOT_SYNC_PEERS."
            case .invalidSyncRoles:
                "CIABOT_SYNC_ROLES must be a comma-separated list of dossiers and video, or none."
            case .invalidRaadsURL:
                "CIABOT_RAADS_URL must be an https:// link of at most 500 characters without spaces, < or >."
            }
        }
    }

    package let token: String
    package let databasePath: String
    package let devGuildID: UInt64?
    package let commandName: String
    /// The page `/cia raads take` links to, or an empty string for none (spec §2.1, §12).
    package let raadsURL: String
    package let syncRoles: SyncRoleSettings?
    package let syncState: SyncStateSettings?

    package var description: String { "StartupSettings" }

    package init(environment: [String: String]) throws(ValidationError) {
        guard let token = environment["DISCORD_TOKEN"]?.trimmingCharacters(in: .whitespacesAndNewlines),
            !token.isEmpty else {
            throw .missingToken
        }
        self.token = token
        databasePath = Self.resolveDatabasePath(environment)

        if let rawGuildID = environment["CIABOT_DEV_GUILD_ID"] {
            let value = rawGuildID.trimmingCharacters(in: .whitespacesAndNewlines)
            guard value.wholeMatch(of: #/[0-9]+/#) != nil, let id = UInt64(value), id != 0 else {
                throw .invalidDevGuildID
            }
            devGuildID = id
        } else {
            devGuildID = nil
        }

        let name = (environment["CIABOT_COMMAND_NAME"] ?? "cia")
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        guard name.wholeMatch(of: #/[a-z0-9_-]{1,26}/#) != nil else {
            throw .invalidCommandName
        }
        guard name != "tally", name != "leaderboard" else {
            throw .reservedCommandName
        }
        commandName = name

        guard let link = RaadsCommands.link(environment["CIABOT_RAADS_URL"] ?? "") else {
            throw .invalidRaadsURL
        }
        raadsURL = link
        (syncState, syncRoles) = try SyncSettings.resolve(environment)
    }

    private static func resolveDatabasePath(_ environment: [String: String]) -> String {
        if let path = environment["CIABOT_DB"]?.trimmingCharacters(in: .whitespacesAndNewlines), !path.isEmpty {
            return path
        }
        if let firstDirectory = environment["STATE_DIRECTORY"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .split(separator: ":", maxSplits: 1, omittingEmptySubsequences: false).first,
            !firstDirectory.isEmpty {
            return (String(firstDirectory) as NSString).appendingPathComponent("ciabot.db")
        }
        return "./ciabot.db"
    }
}
