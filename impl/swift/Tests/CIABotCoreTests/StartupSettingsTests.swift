import Foundation
import Testing

@testable import CIABotCore

private let dummyToken = "dummy-discord-token"

private func sqlitePath(_ location: DatabaseLocation) -> String? {
    guard case .sqlite(let path) = location else { return nil }
    return path
}

@Test func startupDefaults() throws {
    let settings = try StartupSettings(environment: ["DISCORD_TOKEN": " \t\(dummyToken)\n"])

    #expect(settings.token == dummyToken)
    #expect(sqlitePath(settings.databaseLocation) == "./ciabot.db")
    #expect(settings.devGuildID == nil)
    #expect(settings.commandName == "cia")
    #expect(!String(describing: settings).contains(dummyToken))
    #expect(!String(reflecting: settings).contains(dummyToken))
}

@Test func databasePathPrecedence() throws {
    let explicitPath = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "CIABOT_DB": " /var/lib/custom database.db ",
        "STATE_DIRECTORY": "/var/lib/first:/var/lib/second",
    ])
    #expect(sqlitePath(explicitPath.databaseLocation) == "/var/lib/custom database.db")

    let statePath = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "CIABOT_DB": " ",
        "STATE_DIRECTORY": "/var/lib/first/:/var/lib/second",
    ])
    #expect(sqlitePath(statePath.databaseLocation) == "/var/lib/first/ciabot.db")

    let emptyFirstEntry = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "STATE_DIRECTORY": ":/var/lib/second",
    ])
    #expect(sqlitePath(emptyFirstEntry.databaseLocation) == "./ciabot.db")
}

@Test(arguments: [[:], ["DISCORD_TOKEN": ""], ["DISCORD_TOKEN": " \t\n"]])
func rejectsMissingOrBlankToken(environment: [String: String]) {
    let expected = StartupSettings.ValidationError.missingToken
    #expect(throws: expected) { try StartupSettings(environment: environment) }
    #expect(expected.description.contains("DISCORD_TOKEN"))
}

@Test func parsesDevelopmentGuild() throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "CIABOT_DEV_GUILD_ID": " \(UInt64.max)\n",
    ])
    #expect(settings.devGuildID == UInt64.max)
}

@Test(arguments: ["0", "00", " ", "-1", "+123", "123abc", "18446744073709551616", dummyToken])
func rejectsInvalidDevelopmentGuild(value: String) {
    let expected = StartupSettings.ValidationError.invalidDevGuildID
    #expect(throws: expected) {
        try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_DEV_GUILD_ID": value])
    }
    #expect(expected.description.contains("CIABOT_DEV_GUILD_ID"))
    #expect(!expected.description.contains(dummyToken))
}

@Test func normalizesValidCommandNames() throws {
    let normalized = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "CIABOT_COMMAND_NAME": " \tCiA_2-Dev\n",
    ])
    #expect(normalized.commandName == "cia_2-dev")

    let longestName = String(repeating: "a", count: 26)
    let boundary = try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_COMMAND_NAME": longestName])
    #expect(boundary.commandName == longestName)
}

@Test(arguments: [" ", "cia bot", "/cia", "ciá", "cia\nadmin", String(repeating: "a", count: 27), "!" + dummyToken])
func rejectsInvalidCommandNames(value: String) {
    let expected = StartupSettings.ValidationError.invalidCommandName
    #expect(throws: expected) {
        try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_COMMAND_NAME": value])
    }
    #expect(expected.description.contains("CIABOT_COMMAND_NAME"))
    #expect(!expected.description.contains(dummyToken))
}

@Test(arguments: ["tally", " LeaderBOARD\n"])
func rejectsReservedCommandNames(value: String) {
    let expected = StartupSettings.ValidationError.reservedCommandName
    #expect(throws: expected) {
        try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_COMMAND_NAME": value])
    }
    #expect(expected.description.contains("CIABOT_COMMAND_NAME"))
    #expect(!expected.description.contains(dummyToken))
}

@Test func startupParsesPostgreSQLBeforeOpeningStorage() throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken,
        "DB_URL": "postgres://db.example", "DB_USERNAME": "bot",
        "DB_PASSWORD": "dummy@password", "DB_DBNAME": "ciabot",
        "STATE_DIRECTORY": "/tmp/unused",
    ])
    guard case .postgresql(let database) = settings.databaseLocation else {
        Issue.record("Expected PostgreSQL startup configuration.")
        return
    }
    #expect(database.host == "db.example")
    #expect(!String(reflecting: settings).contains("dummy%40password"))
    #expect(!String(reflecting: settings).contains("dummy@password"))
    #expect(throws: StartupSettings.ValidationError.invalidDatabaseLocation(.invalidCIABotDB)) {
        try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_DB": "postgres://missing-user/ciabot"])
    }
}

@Test func startupDatabaseDiagnosticsNameTheAffectedSettingsWithoutValues() {
    let dummyPassword = "dummy@password"
    let encodedPassword = "dummy%40password"
    let dummyPEM = "dummy-PEM-contents"
    let dummyPath = "/tmp/dummy-ca-path.pem"
    let defaults = [
        "DISCORD_TOKEN": dummyToken, "DB_URL": "postgres://localhost?sslmode=disable",
        "DB_USERNAME": "bot", "DB_PASSWORD": dummyPassword, "DB_DBNAME": "ciabot",
    ]
    let cases: [([String: String], [String])] = [
        (["DB_PASSWORD": ""], ["DB_PASSWORD"]),
        (["DB_PORT": "nope"], ["DB_PORT"]),
        (["DB_URL": "postgres://bot:\(encodedPassword)@localhost"], ["DB_URL", "DB_USERNAME", "DB_PASSWORD"]),
        (["DB_CACERT": dummyPEM], ["DB_URL", "sslmode=disable", "DB_CACERT"]),
        (["DB_SSLROOTCERT": dummyPath], ["DB_URL", "sslmode=disable", "DB_SSLROOTCERT"]),
        (["DB_CACERT": dummyPEM, "DB_SSLROOTCERT": dummyPath], ["DB_URL", "sslmode=disable", "DB_CACERT", "DB_SSLROOTCERT"]),
    ]
    for (overrides, expectedNames) in cases {
        do {
            _ = try StartupSettings(environment: defaults.merging(overrides) { _, override in override })
            Issue.record("Expected invalid database settings")
        } catch {
            guard case .invalidDatabaseLocation(let databaseError) = error else {
                Issue.record("Expected a database setting error")
                continue
            }
            #expect(error.description == databaseError.localizedDescription)
            for name in expectedNames {
                #expect(error.description.contains(name))
            }
            let redacted = [dummyToken, dummyPassword, encodedPassword, dummyPEM, dummyPath].allSatisfy { secret in
                !error.description.contains(secret) && !String(reflecting: error).contains(secret)
            }
            #expect(redacted)
        }
    }
}

@Test func startupSyncModeSelection() throws {
    var env = ["DISCORD_TOKEN": dummyToken, "CIABOT_SYNC_ACT": "unused"]
    let disabled = try StartupSettings(environment: env)
    #expect(disabled.syncState == nil && disabled.syncRoles == nil)
    env["CIABOT_SYNC_CHANNEL"] = "12"
    env["CIABOT_SYNC_PEERS"] = " 3, 4 "
    env["CIABOT_SYNC_ACT"] = nil
    for mode in [nil, "state"] {
        env["CIABOT_SYNC_MODE"] = mode
        let result = try StartupSettings(environment: env)
        let state = try #require(result.syncState)
        #expect(result.syncRoles == nil)
        #expect(state.channel == 12 && state.peers == [3, 4] && state.act && state.expectedGuild == nil)
    }
    env["CIABOT_SYNC_ROLE_GUILD"] = "1"
    env["CIABOT_SYNC_ROLES"] = "none"
    env["CIABOT_SYNC_ACT"] = " False "
    env["CIABOT_SYNC_MODE"] = "both"
    let both = try StartupSettings(environment: env)
    #expect(both.syncRoles?.roles == [])
    #expect(both.syncState?.act == false && both.syncState?.expectedGuild == 1)
    for mode in [nil, "roles"] {
        env["CIABOT_SYNC_MODE"] = mode
        let observer = try StartupSettings(environment: env)
        #expect(observer.syncState == nil && observer.syncRoles?.roles == [])
    }
}

@Test func startupRejectsInvalidSyncVariables() {
    let channel = "CIABOT_SYNC_CHANNEL", peers = "CIABOT_SYNC_PEERS", guild = "CIABOT_SYNC_ROLE_GUILD"
    let roles = "CIABOT_SYNC_ROLES", mode = "CIABOT_SYNC_MODE", act = "CIABOT_SYNC_ACT"
    let invalid: [([String: String], String)] = [
        ([mode: "other"], mode), ([channel: "1"], peers), ([peers: "2"], channel),
        ([channel: "0", peers: "1"], channel), ([channel: "1", peers: "0"], peers),
        ([channel: "1", peers: "1,"], peers), ([channel: "1", peers: "2", act: "yes"], act),
        ([channel: "1", peers: (1...26).map(String.init).joined(separator: ",")], peers),
        ([channel: "1", peers: "2", mode: "state", guild: "1"], guild),
        ([channel: "1", peers: "2", mode: "state", roles: "none"], roles),
        ([channel: "1", peers: "2", mode: "both", roles: "none"], guild),
        ([channel: "1", peers: "2", mode: "roles", guild: "3"], roles),
        ([channel: "1", peers: "2", guild: "1"], roles),
    ]
    for (env, key) in invalid {
        do {
            _ = try StartupSettings(environment: env.merging(["DISCORD_TOKEN": dummyToken]) { $1 })
            Issue.record("Accepted invalid configuration for \(key)")
        } catch { #expect(error.description.contains(key)) }
    }
}

@Test func startupSyncUsesUnsignedSnowflakesInBothProtocols() throws {
    let max = String(UInt64.max)
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": dummyToken, "CIABOT_SYNC_MODE": "both", "CIABOT_SYNC_CHANNEL": max,
        "CIABOT_SYNC_ROLE_GUILD": max, "CIABOT_SYNC_PEERS": max, "CIABOT_SYNC_ROLES": "none",
    ])
    #expect(settings.syncRoles?.peers == [UInt64.max])
    #expect(settings.syncState?.expectedGuild == UInt64.max && settings.syncState?.channel == UInt64.max)
}
