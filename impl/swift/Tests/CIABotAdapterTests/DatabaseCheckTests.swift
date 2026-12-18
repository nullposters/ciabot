import CIABotCore
import Foundation
import Testing

@testable import CIABot

private let requiredPostgreSQLArguments = [
    ["--check-database", "--require-postgresql"],
    ["--require-postgresql", "--check-database"],
]

@Test(arguments: requiredPostgreSQLArguments)
private func requiredPostgreSQLRejectsSQLiteBeforeProbing(arguments: [String]) async {
    var diagnostics: [String] = []
    let status = await CIABot.databaseCheckExitCode(
        arguments: arguments, environment: ["CIABOT_DB": "test.db"], diagnostic: { diagnostics.append($0) }
    ) { _ in
        Issue.record("The health check attempted to probe SQLite.")
    }
    #expect(status == EXIT_FAILURE)
    #expect(diagnostics == [
        "Set CIABOT_DB=postgresql and configure DB_URL, DB_USERNAME, DB_PASSWORD and DB_DBNAME for this deployment."
    ])
}

@Test(arguments: requiredPostgreSQLArguments)
private func requiredPostgreSQLProbesPostgreSQLWithoutDiscordSettings(arguments: [String]) async {
    let environment = [
        "CIABOT_DB": "postgresql", "DB_URL": "postgresql://db.example.test",
        "DB_USERNAME": "bot", "DB_PASSWORD": "dummy", "DB_DBNAME": "ciabot",
    ]
    var probed = false
    let status = await CIABot.databaseCheckExitCode(
        arguments: arguments, environment: environment, diagnostic: { Issue.record("\($0)") }
    ) { location in
        guard case .postgresql(let connection) = location else {
            Issue.record("The health check did not select PostgreSQL.")
            return
        }
        #expect(connection.host == "db.example.test")
        probed = true
    }
    #expect(status == EXIT_SUCCESS)
    #expect(probed)
}

@Test private func databaseCheckProbesSQLiteWithoutDiscordSettings() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    let path = directory.appendingPathComponent("test.db").path
    let store = try await GuildStore.open(location: .sqlite(path: path))
    try await store.close()

    let status = await CIABot.databaseCheckExitCode(
        arguments: ["--check-database"], environment: ["CIABOT_DB": path], diagnostic: { Issue.record("\($0)") }
    )
    #expect(status == EXIT_SUCCESS)
}
