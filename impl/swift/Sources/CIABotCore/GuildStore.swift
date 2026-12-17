import Foundation
import SQLiteNIO

package actor GuildStore {
    package enum StoreError: Error, Equatable {
        case closed
        case unknownGuild(UInt64)
        case unknownTally(String)
        case cannotRenameTally
        case invalidTimestamp
        case invalidStoredValue
    }

    // SQL in the store's extensions shares this connection exclusively inside transaction blocks.
    let database: SQLiteConnection
    private let threadPool: NIOThreadPool
    var syncSession: SyncSession?
    // Access only while holding the connection. COMMIT publishes these, ROLLBACK discards them.
    var stagedChanges: [SyncChange] = []
    private var isRetired = false
    private var inUse = false
    private var waiters: [@Sendable () -> Void] = []

    private init(database: SQLiteConnection, threadPool: NIOThreadPool) {
        self.database = database
        self.threadPool = threadPool
    }

    deinit {
        if !database.isClosed {
            database.close().whenComplete { [threadPool] _ in
                threadPool.shutdownGracefully { _ in }
            }
        }
    }

    package static func open(settings: StartupSettings) async throws -> GuildStore {
        // A connection waiting on SQLite's write lock must leave the lock owner a worker to commit.
        let threadPool = NIOThreadPool(numberOfThreads: 1)
        threadPool.start()
        let database: SQLiteConnection
        do {
            database = try await SQLiteConnection.open(
                storage: .file(path: settings.databasePath), threadPool: threadPool,
                on: MultiThreadedEventLoopGroup.singleton.any()
            )
        } catch {
            try await threadPool.shutdownGracefully()
            throw error
        }
        let store = GuildStore(database: database, threadPool: threadPool)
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
                    generation TEXT NOT NULL,
                    UNIQUE (guild_id, name)
                )
                """)
            // Positions can be reused after deletion and reassigned by settings imports.
            let columns = try await database.query("PRAGMA table_info(tallies)")
            if !columns.contains(where: { $0.column("name")?.string == "generation" }) {
                _ = try await database.query("ALTER TABLE tallies ADD COLUMN generation TEXT NOT NULL DEFAULT ''")
                _ = try await database.query("UPDATE tallies SET generation = hex(randomblob(16))")
            }
            _ = try await database.query("""
                CREATE TABLE IF NOT EXISTS tally_counts (
                    guild_id TEXT NOT NULL,
                    tally_name TEXT NOT NULL,
                    author_id TEXT NOT NULL,
                    total TEXT NOT NULL CHECK (total <> '0'),
                    last_counted_at REAL NOT NULL,
                    PRIMARY KEY (guild_id, tally_name, author_id),
                    FOREIGN KEY (guild_id, tally_name) REFERENCES tallies(guild_id, name) ON DELETE CASCADE
                )
                """)
            // IDs and totals use unsigned decimal text. Length then digits orders the full UInt64 range.
            _ = try await database.query("""
                CREATE INDEX IF NOT EXISTS tally_ranking ON tally_counts (
                    guild_id, tally_name, length(total) DESC, total DESC, last_counted_at, length(author_id), author_id
                )
                """)
            try await createDossierTables()
            try await createRaadsTable()
            try await createSyncTables()
        }
    }

    package func close() async throws {
        await acquireConnection()
        defer { releaseConnection() }
        try await closeConnection()
    }

    private func closeConnection() async throws {
        isRetired = true
        guard !database.isClosed else { return }
        try await database.close().get()
        try await threadPool.shutdownGracefully()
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
            let previous = try await requireSettings(for: guildID)
            var settings = previous
            let result = try edit(&settings)
            try settings.validate(guildID: guildID)
            try await saveSettings(settings, for: guildID)
            if syncSession?.guild == guildID {
                if settings.pausedUntil != previous.pausedUntil || settings.pausedForever != previous.pausedForever {
                    stage(.pause, guild: guildID)
                }
                settings.pausedUntil = previous.pausedUntil
                settings.pausedForever = previous.pausedForever
                if try Self.different(settings, previous) { stage(.settings, guild: guildID) }
            }
            return result
        }
    }

    package struct TallySnapshot: Sendable {
        let definitions: TallyDefinitions
        fileprivate let generations: [String: String]
    }

    func tallySnapshot(for guildID: UInt64) async throws -> TallySnapshot {
        try await transaction(writing: false) { try await storedTallySnapshot(for: guildID) }
    }

    private func storedTallySnapshot(for guildID: UInt64) async throws -> TallySnapshot {
        let rows = try await database.query(
            "SELECT definition, generation FROM tallies WHERE guild_id = ? ORDER BY position", [.text(String(guildID))]
        )
        var generations = [String: String]()
        let definitions = try TallyDefinitions(rows.map { row in
            let tally = try Self.decode(TallyDefinition.self, from: row, column: "definition")
            guard let generation = row.column("generation")?.string else { throw StoreError.invalidStoredValue }
            generations[tally.name] = generation
            return tally
        })
        return TallySnapshot(definitions: definitions, generations: generations)
    }

    package func tallies(for guildID: UInt64) async throws -> TallyDefinitions {
        try await tallySnapshot(for: guildID).definitions
    }

    func storedTallies(for guildID: UInt64) async throws -> TallyDefinitions {
        try await storedTallySnapshot(for: guildID).definitions
    }

    private func insert(_ tally: TallyDefinition, for guildID: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO tallies (guild_id, name, definition, generation) VALUES (?, ?, ?, hex(randomblob(16)))
            """, [.text(String(guildID)), .text(tally.name), try Self.json(tally)])
    }

    /// Run planning against one consistent snapshot, and optionally save the plan under the same lock.
    package func editConfiguration<Result: Sendable>(
        for guildID: UInt64, apply: Bool,
        _ edit: @Sendable (inout GuildSettings, inout TallyDefinitions) throws -> Result
    ) async throws -> Result {
        try await transaction(writing: apply) {
            let previous = try await requireSettings(for: guildID)
            let oldTallies = try await storedTallies(for: guildID)
            var settings = previous
            var tallies = oldTallies
            let result = try edit(&settings, &tallies)
            settings.pausedUntil = previous.pausedUntil
            settings.pausedForever = previous.pausedForever
            try settings.validate(guildID: guildID)
            guard apply else { return result }
            if try await saveConfiguration(settings, tallies, previous: previous, oldTallies: oldTallies, guildID: guildID) {
                stage(.settings, guild: guildID)
                let kept = Set(tallies.all.map(\.name))
                for removed in oldTallies.all where !kept.contains(removed.name) {
                    stage(.counts(removed.name), guild: guildID)
                }
            }
            return result
        }
    }

    private static func different<T: Encodable>(_ first: T, _ second: T) throws -> Bool {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        return try encoder.encode(first) != encoder.encode(second)
    }

    @discardableResult
    func saveConfiguration(_ settings: GuildSettings, _ tallies: TallyDefinitions, previous: GuildSettings,
                           oldTallies: TallyDefinitions, guildID: UInt64) async throws -> Bool {
        let changeSettings = try Self.different(previous, settings)
        let changeTallies = try Self.different(oldTallies.all, tallies.all)
        if changeSettings {
            try await saveSettings(settings, for: guildID)
        }
        if changeTallies {
            let names = Set(tallies.all.map(\.name))
            for removed in oldTallies.all where !names.contains(removed.name) {
                _ = try await database.query("DELETE FROM tallies WHERE guild_id = ? AND name = ?",
                                             [.text(String(guildID)), .text(removed.name)])
            }
            // Reorder retained tallies without replacing their generation or counts.
            for tally in tallies.all {
                _ = try await database.query("""
                    INSERT INTO tallies (guild_id, name, definition, generation) VALUES (?, ?, ?, hex(randomblob(16)))
                    ON CONFLICT (guild_id, name) DO UPDATE
                    SET position = excluded.position, definition = excluded.definition
                    """, [.text(String(guildID)), .text(tally.name), try Self.json(tally)])
            }
        }
        return changeSettings || changeTallies
    }

    func saveSettings(_ settings: GuildSettings, for guildID: UInt64) async throws {
        _ = try await database.query("UPDATE guilds SET settings = ? WHERE id = ?", [
            try Self.json(settings), .text(String(guildID)),
        ])
    }

    func requireSettings(for guildID: UInt64) async throws -> GuildSettings {
        guard let settings = try await storedSettings(for: guildID) else { throw StoreError.unknownGuild(guildID) }
        return settings
    }

    private func storedSettings(for guildID: UInt64) async throws -> GuildSettings? {
        let rows = try await database.query("SELECT settings FROM guilds WHERE id = ?", [.text(String(guildID))])
        guard let row = rows.first else { return nil }
        let settings = try Self.decode(GuildSettings.self, from: row, column: "settings")
        try settings.validate(guildID: guildID)
        return settings
    }

    static func json(_ value: some Encodable) throws -> SQLiteData {
        .text(String(decoding: try JSONEncoder().encode(value), as: UTF8.self))
    }

    static func decode<T: Decodable>(_ type: T.Type, from row: SQLiteRow, column: String) throws -> T {
        guard case .text(let json) = row.column(column) else { throw StoreError.invalidStoredValue }
        return try JSONDecoder().decode(type, from: Data(json.utf8))
    }

    func transaction<Result: Sendable>(
        writing: Bool = true, afterCommit: () -> Void = {}, _ operation: () async throws -> Result
    ) async throws -> Result {
        await acquireConnection()
        return try await runTransaction(writing: writing, afterCommit: afterCommit, operation)
    }

    /// Reserve a place in the same FIFO as writes before returning to the gateway.
    /// The delivery worker awaits the result, so intake need not wait for SQLite.
    func queueRead<Result: Sendable>(
        _ operation: @escaping @Sendable (isolated GuildStore) async throws -> Result
    ) -> Task<Result, Error> {
        let turn = database.eventLoop.makePromise(of: Void.self)
        reserveConnection { turn.succeed(()) }
        return Task {
            try await turn.futureResult.get()
            return try await runTransaction(writing: false) { try await operation(self) }
        }
    }

    private func runTransaction<Result: Sendable>(
        writing: Bool, afterCommit: () -> Void = {}, _ operation: () async throws -> Result
    ) async throws -> Result {
        defer {
            stagedChanges.removeAll(keepingCapacity: true)
            releaseConnection()
        }
        guard !isRetired else { throw StoreError.closed }
        // Acquire SQLite's write lock before reading the value a mutation will change.
        _ = try await database.query(writing ? "BEGIN IMMEDIATE" : "BEGIN")
        do {
            let result = try await operation()
            _ = try await database.query("COMMIT")
            afterCommit()
            for change in stagedChanges { syncSession?.append(change) }
            return result
        } catch let transactionError {
            do {
                // Await the future so caller cancellation cannot skip cleanup and leave the write lock held.
                _ = try await database.query("ROLLBACK").get()
            } catch {
                try await closeConnection()
            }
            throw transactionError
        }
    }

    // An actor can run another request at each await. Hold this connection until the whole
    // transaction finishes, including COMMIT or ROLLBACK.
    func acquireConnection() async {
        await withCheckedContinuation { continuation in
            reserveConnection { continuation.resume() }
        }
    }

    private func reserveConnection(_ start: @escaping @Sendable () -> Void) {
        if inUse {
            waiters.append(start)
        } else {
            inUse = true
            start()
        }
    }

    func releaseConnection() {
        if waiters.isEmpty {
            inUse = false
        } else {
            waiters.removeFirst()()
        }
    }
}

extension GuildStore {
    package func createTally(_ tally: TallyDefinition, for guildID: UInt64) async throws {
        try await transaction {
            _ = try await requireSettings(for: guildID)
            let previous = try await storedTallies(for: guildID)
            _ = try TallyDefinitions(previous.all + [tally])
            try await insert(tally, for: guildID)
            stage(.settings, guild: guildID)
        }
    }

    @discardableResult
    package func updateTally(
        _ name: String, for guildID: UInt64, _ edit: @Sendable (TallyDefinition) throws -> TallyDefinition
    ) async throws -> TallyDefinition {
        try await updateTally(name, for: guildID) { current in
            let updated = try edit(current)
            return (updated, updated)
        }
    }

    package func updateTally<Result: Sendable>(
        _ name: String, for guildID: UInt64, _ edit: @Sendable (TallyDefinition) throws -> (TallyDefinition, Result)
    ) async throws -> Result {
        try await transaction {
            let previous = try await requireTally(name, for: guildID)
            let (updated, result) = try edit(previous)
            guard updated.name == name else { throw StoreError.cannotRenameTally }
            _ = try await database.query("UPDATE tallies SET definition = ? WHERE guild_id = ? AND name = ?", [
                try Self.json(updated), .text(String(guildID)), .text(name),
            ])
            if try Self.different(updated, previous) { stage(.settings, guild: guildID) }
            return result
        }
    }

    package func resetTally(_ name: String, for guildID: UInt64) async throws {
        try await transaction {
            _ = try await requireTally(name, for: guildID)
            _ = try await database.query("DELETE FROM tally_counts WHERE guild_id = ? AND tally_name = ?", [
                .text(String(guildID)), .text(name),
            ])
            stage(.counts(name), guild: guildID)
        }
    }

    package func deleteTally(_ name: String, for guildID: UInt64) async throws {
        try await transaction {
            let deleted = try await database.query("DELETE FROM tallies WHERE guild_id = ? AND name = ? RETURNING name", [
                .text(String(guildID)), .text(name),
            ])
            guard !deleted.isEmpty else { throw StoreError.unknownTally(name) }
            stage(.settings, guild: guildID)
            // If recreated before the next send, the peer must also lose the old counts.
            stage(.counts(name), guild: guildID)
        }
    }

    func requireTally(
        _ name: String, for guildID: UInt64, matchedIn snapshot: TallySnapshot? = nil
    ) async throws -> TallyDefinition {
        let rows = try await database.query("SELECT definition, generation FROM tallies WHERE guild_id = ? AND name = ?", [
            .text(String(guildID)), .text(name),
        ])
        guard let row = rows.first else { throw StoreError.unknownTally(name) }
        if let snapshot, snapshot.generations[name] != row.column("generation")?.string {
            throw StoreError.unknownTally(name)
        }
        return try Self.decode(TallyDefinition.self, from: row, column: "definition")
    }

    /// Apply a tally matched against the original message. Cooldown suppresses only the increment.
    @discardableResult
    package func recordMatch(
        _ name: String, for guildID: UInt64, originalAuthorID: UInt64, at timestamp: Date,
        matchedIn snapshot: TallySnapshot? = nil, messageID: UInt64? = nil
    ) async throws -> (count: TallyCount?, reaction: ReactionValue) {
        guard timestamp.timeIntervalSince1970.isFinite, timestamp.timeIntervalSince1970 >= 0 else { throw StoreError.invalidTimestamp }
        guard originalAuthorID != 0 else { throw StoreError.invalidStoredValue }
        return try await transaction {
            let tally = try await requireTally(name, for: guildID, matchedIn: snapshot)
            let update = TallyCountUpdate(
                tally: tally, guildID: guildID, originalAuthorID: originalAuthorID, messageTimestamp: timestamp
            )
            let key: [SQLiteData] = [
                .text(String(update.key.guildID)), .text(update.key.tallyName), .text(String(update.key.originalAuthorID)),
            ]
            let rows = try await database.query("""
                SELECT total, last_counted_at FROM tally_counts WHERE guild_id = ? AND tally_name = ? AND author_id = ?
                """, key)
            let previous = try rows.first.map(Self.count(from:))
            guard var next = try update.countToSave(after: previous) else { return (nil, update.reaction) }
            if let messageID, syncSession?.guild == guildID {
                guard try await rememberSyncSource(guild: guildID, tally: name, message: messageID,
                                                   pending: "counts:" + name) else {
                    return (nil, update.reaction)
                }
                if let previous, previous.lastCountedAt > timestamp {
                    next = TallyCount(total: next.total, lastCountedAt: previous.lastCountedAt)
                }
                stage(.delta(.count(tally: name, user: originalAuthorID, message: messageID, at: timestamp)), guild: guildID)
            }
            try await saveCount(next, key: key)
            return (next, update.reaction)
        }
    }

    func saveCount(_ count: TallyCount, key: [SQLiteData]) async throws {
        _ = try await database.query("""
            INSERT INTO tally_counts (guild_id, tally_name, author_id, total, last_counted_at)
            VALUES (?, ?, ?, ?, ?)
            ON CONFLICT (guild_id, tally_name, author_id) DO UPDATE SET
                total = excluded.total, last_counted_at = excluded.last_counted_at
            """, key + [.text(String(count.total)), .float(count.lastCountedAt.timeIntervalSinceReferenceDate)])
    }

    package func leaderboard(_ name: String, for guildID: UInt64) async throws -> TallyLeaderboard {
        try await transaction(writing: false) {
            let tally = try await requireTally(name, for: guildID)
            let rows = try await rankedCounts(name, for: guildID, limit: 10)
            var counts: [TallyCount.Key: TallyCount] = [:]
            for (author, count) in rows {
                let key = TallyCount.Key(guildID: guildID, tallyName: name, originalAuthorID: author)
                counts[key] = count
            }
            return TallyLeaderboard(tally: tally, guildID: guildID, counts: counts)
        }
    }

    package func rankedCandidates(_ name: String, for guildID: UInt64, excluding users: [UInt64] = []) async throws
        -> (tally: TallyDefinition, entries: [(userID: UInt64, count: UInt64)]) {
        try await transaction(writing: false) {
            let tally = try await requireTally(name, for: guildID)
            // Only role lookups consume the extra twenty places allowed by §5.4.
            let counts = try await rankedCounts(name, for: guildID, excluding: users, limit: 30)
            return (tally, counts.map { ($0.userID, $0.count.total) })
        }
    }

    func rankedCounts(_ name: String, for guildID: UInt64, excluding users: [UInt64] = [], limit: Int = -1) async throws
        -> [(userID: UInt64, count: TallyCount)] {
        var bindings: [SQLiteData] = [.text(String(guildID)), .text(name)]
        let placeholders = Array(repeating: "?", count: users.count).joined(separator: ",")
        let filter = users.isEmpty ? "" : "AND author_id NOT IN (\(placeholders))"
        bindings += users.map { .text(String($0)) }
        bindings.append(.integer(SQLiteInt64(limit)))
        let rows = try await database.query("""
            SELECT author_id, total, last_counted_at FROM tally_counts WHERE guild_id = ? AND tally_name = ? \(filter)
            ORDER BY length(total) DESC, total DESC, last_counted_at, length(author_id), author_id LIMIT ?
            """, bindings)
        return try rows.map { row in
            guard case .text(let raw) = row.column("author_id"), let author = UInt64(raw), author > 0,
                  String(author) == raw else {
                throw StoreError.invalidStoredValue
            }
            return (author, try Self.count(from: row))
        }
    }

    static func count(from row: SQLiteRow) throws -> TallyCount {
        guard let total = row.column("total")?.string.flatMap(UInt64.init), total > 0,
            let timestamp = row.column("last_counted_at")?.double, timestamp.isFinite
        else { throw StoreError.invalidStoredValue }
        return TallyCount(total: total, lastCountedAt: Date(timeIntervalSinceReferenceDate: timestamp))
    }
}
