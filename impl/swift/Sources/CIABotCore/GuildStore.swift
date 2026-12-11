import Foundation
import SQLiteNIO

package actor GuildStore {
    package enum StoreError: Error, Equatable {
        case closed
        case unknownGuild(UInt64)
        case invalidStoredValue
    }

    private let database: SQLiteConnection
    private var inUse = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    private init(database: SQLiteConnection) {
        self.database = database
    }

    deinit {
        if !database.isClosed { _ = database.close() }
    }

    package static func open(settings: StartupSettings) async throws -> GuildStore {
        let database = try await SQLiteConnection.open(storage: .file(path: settings.databasePath))
        let store = GuildStore(database: database)
        do {
            _ = try await database.query("PRAGMA busy_timeout = 5000")
            _ = try await database.query("PRAGMA foreign_keys = ON")
            try await store.createTables()
            return store
        } catch {
            try await store.close()
            throw error
        }
    }

    private func createTables() async throws {
        try await transaction {
            _ = try await database.query("""
                CREATE TABLE IF NOT EXISTS guilds (
                    id TEXT PRIMARY KEY NOT NULL,
                    settings TEXT NOT NULL
                )
                """)
            _ = try await database.query("""
                CREATE TABLE IF NOT EXISTS tallies (
                    position INTEGER PRIMARY KEY,
                    guild_id TEXT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
                    name TEXT NOT NULL,
                    definition TEXT NOT NULL,
                    UNIQUE (guild_id, name)
                )
                """)
        }
    }

    package func close() async throws {
        await acquireConnection()
        defer { releaseConnection() }
        if !database.isClosed { try await database.close() }
    }

    /// Only inserting a new guild seeds tallies. An existing guild can intentionally have none.
    @discardableResult
    package func observe(_ guildID: UInt64) async throws -> GuildSettings {
        try await transaction {
            if let existing = try await storedSettings(for: guildID) { return existing }
            let settings = GuildSettings.defaults
            _ = try await database.query("INSERT INTO guilds (id, settings) VALUES (?, ?)", [
                .text(String(guildID)), try Self.json(settings),
            ])
            for tally in TallyDefinitions.defaults.all {
                try await insert(tally, for: guildID)
            }
            return settings
        }
    }

    package func settings(for guildID: UInt64) async throws -> GuildSettings {
        try await transaction(writing: false) {
            try await requireSettings(for: guildID)
        }
    }

    @discardableResult
    package func updateSettings<Result: Sendable>(
        for guildID: UInt64, _ edit: @Sendable (inout GuildSettings) throws -> Result
    ) async throws -> Result {
        try await transaction {
            var settings = try await requireSettings(for: guildID)
            let result = try edit(&settings)
            try settings.validate()
            _ = try await database.query("UPDATE guilds SET settings = ? WHERE id = ?", [
                try Self.json(settings), .text(String(guildID)),
            ])
            return result
        }
    }

    package func tallies(for guildID: UInt64) async throws -> TallyDefinitions {
        try await transaction(writing: false) {
            try await storedTallies(for: guildID)
        }
    }

    private func storedTallies(for guildID: UInt64) async throws -> TallyDefinitions {
        let rows = try await database.query(
            "SELECT definition FROM tallies WHERE guild_id = ? ORDER BY position", [.text(String(guildID))]
        )
        return try TallyDefinitions(rows.map { try Self.decode(TallyDefinition.self, from: $0, column: "definition") })
    }

    private func insert(_ tally: TallyDefinition, for guildID: UInt64) async throws {
        _ = try await database.query("INSERT INTO tallies (guild_id, name, definition) VALUES (?, ?, ?)", [
            .text(String(guildID)), .text(tally.name), try Self.json(tally),
        ])
    }

    private func requireSettings(for guildID: UInt64) async throws -> GuildSettings {
        guard let settings = try await storedSettings(for: guildID) else { throw StoreError.unknownGuild(guildID) }
        return settings
    }

    private func storedSettings(for guildID: UInt64) async throws -> GuildSettings? {
        let rows = try await database.query("SELECT settings FROM guilds WHERE id = ?", [.text(String(guildID))])
        return try rows.first.map { try Self.decode(GuildSettings.self, from: $0, column: "settings") }
    }

    private static func json(_ value: some Encodable) throws -> SQLiteData {
        .text(String(decoding: try JSONEncoder().encode(value), as: UTF8.self))
    }

    private static func decode<T: Decodable>(_ type: T.Type, from row: SQLiteRow, column: String) throws -> T {
        guard case .text(let json) = row.column(column) else { throw StoreError.invalidStoredValue }
        return try JSONDecoder().decode(type, from: Data(json.utf8))
    }

    private func transaction<Result: Sendable>(
        writing: Bool = true, _ operation: () async throws -> Result
    ) async throws -> Result {
        await acquireConnection()
        defer { releaseConnection() }
        guard !database.isClosed else { throw StoreError.closed }
        // Acquire SQLite's write lock before reading the value a mutation will change.
        _ = try await database.query(writing ? "BEGIN IMMEDIATE" : "BEGIN")
        do {
            let result = try await operation()
            _ = try await database.query("COMMIT")
            return result
        } catch {
            _ = try? await database.query("ROLLBACK")
            throw error
        }
    }

    // An actor can run another request at each await. Hold this connection until the whole
    // transaction finishes, including COMMIT or ROLLBACK.
    private func acquireConnection() async {
        if inUse {
            await withCheckedContinuation { waiters.append($0) }
        } else {
            inUse = true
        }
    }

    private func releaseConnection() {
        if waiters.isEmpty {
            inUse = false
        } else {
            waiters.removeFirst().resume()
        }
    }
}
