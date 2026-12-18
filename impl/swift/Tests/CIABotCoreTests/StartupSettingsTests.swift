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
    #expect(throws: StartupSettings.ValidationError.invalidDatabaseLocation) {
        try StartupSettings(environment: ["DISCORD_TOKEN": dummyToken, "CIABOT_DB": "postgres://missing-user/ciabot"])
    }
}
