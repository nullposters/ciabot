import Foundation
import SQLiteNIO

final class SQLiteStoreDatabase: StoreDatabase {
    private let database: SQLiteConnection
    private let threadPool: NIOThreadPool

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

    static func open(path: String) async throws -> SQLiteStoreDatabase {
        try await open(path: path, probe: false)
    }

    static func openReadOnly(path: String) async throws -> SQLiteStoreDatabase {
        try await open(path: readOnlyFilename(path), probe: true)
    }

    private static func readOnlyFilename(_ path: String) throws -> String {
        guard !path.isEmpty, path != ":memory:", !path.utf8.contains(0) else {
            throw CocoaError(.fileReadInvalidFileName)
        }
        if !path.utf8.starts(with: "file:".utf8) {
            // Escape literal paths without normalizing their spelling or interpreting an authority.
            guard let escaped = path.addingPercentEncoding(withAllowedCharacters: .alphanumerics) else {
                throw CocoaError(.fileReadInvalidFileName)
            }
            return "file:\(escaped)?mode=ro"
        }

        // SQLite parses ASCII delimiters and ignores fragments. Keep the URI spelling and
        // options intact because a VFS can use them to select the actual database file.
        let uri = path.unicodeScalars.prefix { $0 != "#" }
        let parts = uri.split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        let filename = decodeURIPart(parts[0].dropFirst("file:".count))
        guard filename != "", filename != ":memory:" else {
            throw CocoaError(.fileReadInvalidFileName)
        }
        guard let query = parts.dropFirst().first else {
            return "\(String(uri))?mode=ro"
        }
        for option in query.split(separator: "&").reversed() {
            let pair = option.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
            guard decodeURIPart(pair[0]) == "mode" else { continue }
            // Changing a memory database to read-only would probe an unrelated disk file.
            if let value = pair.dropFirst().first, decodeURIPart(value) == "memory" {
                throw CocoaError(.fileReadInvalidFileName)
            }
            break
        }
        // SQLite applies access modes in order, so the last mode can narrow the access to read-only.
        return "\(String(uri))&mode=ro"
    }

    private static func decodeURIPart(_ part: String.UnicodeScalarView.SubSequence) -> String? {
        // SQLite ignores the remainder of a URI component after an encoded NUL.
        let value = String(part)
        let prefix = value.range(of: "%00").map { String(value[..<$0.lowerBound]) } ?? value
        return prefix.removingPercentEncoding
    }

    static func probe(path: String) async throws {
        let store = try await openReadOnly(path: path)
        do {
            try await store.query("SELECT 1 FROM guilds LIMIT 1")
        } catch {
            try? await store.close()
            throw error
        }
        try await store.close()
    }

    private static func open(path: String, probe: Bool) async throws -> SQLiteStoreDatabase {
        // A connection waiting on SQLite's lock must leave the lock owner a worker to commit.
        let threadPool = NIOThreadPool(numberOfThreads: 1)
        threadPool.start()
        let database: SQLiteConnection
        do {
            database = try await SQLiteConnection.open(
                storage: .file(path: path), threadPool: threadPool,
                on: MultiThreadedEventLoopGroup.singleton.any()
            ).get()
        } catch {
            try? await threadPool.shutdownGracefully()
            throw error
        }
        let store = SQLiteStoreDatabase(database: database, threadPool: threadPool)
        do {
            _ = try await database.query(probe ? "PRAGMA busy_timeout = 1500" : "PRAGMA busy_timeout = 5000").get()
            if !probe {
                _ = try await database.query("PRAGMA foreign_keys = ON").get()
                try await store.createTables()
            }
            return store
        } catch {
            try? await store.close()
            throw error
        }
    }

    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        let bindings: [SQLiteData] = values.map { value in
            switch value {
            case .text(let text): .text(text)
            case .integer(let number): .integer(SQLiteInt64(number))
            case .float(let number): .float(number)
            }
        }
        return try await database.query(sql, bindings).get().map { row in
            var columns: [String: StoreValue] = [:]
            for column in row.columns {
                switch column.data {
                case .text(let value): columns[column.name] = .text(value)
                case .integer(let value): columns[column.name] = .integer(Int(value))
                case .float(let value): columns[column.name] = .float(value)
                case .blob, .null: break
                }
            }
            return StoreRow(columns: columns)
        }
    }

    func begin(writing: Bool) async throws {
        guard !database.isClosed else { throw GuildStore.StoreError.closed }
        // Acquire the write lock before reading the value a mutation will change.
        _ = try await database.query(writing ? "BEGIN IMMEDIATE" : "BEGIN").get()
    }

    func commit() async throws {
        _ = try await database.query("COMMIT").get()
    }

    func rollback() async throws {
        do {
            _ = try await database.query("ROLLBACK").get()
        } catch {
            try? await close()
            throw error
        }
    }

    func close() async throws {
        guard !database.isClosed else { return }
        do {
            try await database.close().get()
        } catch {
            try? await threadPool.shutdownGracefully()
            throw error
        }
        try await threadPool.shutdownGracefully()
    }

    private func createTables() async throws {
        try await begin(writing: true)
        do {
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
            try await commit()
        } catch {
            try? await rollback()
            throw error
        }
    }

    private func createSyncTables() async throws {
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS sync_cursor (
                guild TEXT NOT NULL, channel TEXT NOT NULL, message TEXT NOT NULL,
                PRIMARY KEY (guild, channel)
            )
            """)
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS sync_seen (
                guild TEXT NOT NULL, kind TEXT NOT NULL, message TEXT NOT NULL, seen_at REAL NOT NULL,
                pending_item TEXT, displaced INTEGER NOT NULL DEFAULT 0,
                pending_count_author TEXT, pending_count_at REAL,
                PRIMARY KEY (guild, kind, message)
            )
            """)
        let seenColumns = try await database.query("PRAGMA table_info(sync_seen)")
        if !seenColumns.contains(where: { $0.column("name")?.string == "pending_count_author" }) {
            _ = try await database.query("ALTER TABLE sync_seen ADD COLUMN pending_count_author TEXT")
            _ = try await database.query("ALTER TABLE sync_seen ADD COLUMN pending_count_at REAL")
        }
        _ = try await database.query("""
            CREATE INDEX IF NOT EXISTS sync_pending ON sync_seen (guild,pending_item) WHERE pending_item IS NOT NULL
            """)
        _ = try await database.query("CREATE INDEX IF NOT EXISTS sync_expiry ON sync_seen (seen_at)")
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS sync_versions (
                guild TEXT NOT NULL, item TEXT NOT NULL, message TEXT NOT NULL, position INTEGER NOT NULL,
                PRIMARY KEY (guild, item)
            )
            """)
        let previous = try await database.query("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'sync_channel_items'")
        if previous.isEmpty {
            _ = try await database.query("""
                CREATE TABLE sync_channel_items (
                    guild_id TEXT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
                    item TEXT NOT NULL, PRIMARY KEY (guild_id, item))
                """)
            _ = try await database.query("""
                INSERT INTO sync_channel_items (guild_id, item)
                SELECT guild_id, 'dossier:' || user_id FROM dossier_people WHERE guild_id IN (SELECT guild FROM sync_cursor)
                UNION ALL
                SELECT guild_id, 'counts:' || name FROM tallies WHERE guild_id IN (SELECT guild FROM sync_cursor)
                """)
        }
        let deferredCounts = try await database.query("""
            SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'sync_deferred_tally_counts'
            """)
        if deferredCounts.isEmpty {
            _ = try await database.query("""
                CREATE TABLE sync_deferred_tally_counts (
                    guild_id TEXT NOT NULL, item TEXT NOT NULL, author_id TEXT NOT NULL,
                    total TEXT NOT NULL CHECK (total <> '0'), last_counted_at REAL NOT NULL,
                    PRIMARY KEY (guild_id, item, author_id),
                    FOREIGN KEY (guild_id, item) REFERENCES sync_channel_items(guild_id, item) ON DELETE CASCADE)
                """)
            for statement in StoreSession.migrateDeferredTallyCredits { _ = try await database.query(statement) }
        }
    }

    private func createDossierTables() async throws {
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS dossier_people (
                guild_id TEXT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
                user_id TEXT NOT NULL, enlisted REAL NOT NULL, generation TEXT NOT NULL,
                PRIMARY KEY (guild_id, user_id))
            """)
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS dossier_days (
                guild_id TEXT NOT NULL, user_id TEXT NOT NULL, day INTEGER NOT NULL, totals TEXT NOT NULL,
                PRIMARY KEY (guild_id, user_id, day),
                FOREIGN KEY (guild_id, user_id) REFERENCES dossier_people(guild_id, user_id) ON DELETE CASCADE)
            """)
        _ = try await database.query("CREATE INDEX IF NOT EXISTS dossier_expiry ON dossier_days(day)")
    }

    private func createRaadsTable() async throws {
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS raads_scores (
                guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
                score INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
                PRIMARY KEY (guild_id, user_id))
            """)
        // Upgrade the opt-in board and its partial index, preserving each member's score.
        let columns = try await database.query("PRAGMA table_info(raads_scores)")
        if columns.contains(where: { $0.column("name")?.string == "on_leaderboard" }) {
            _ = try await database.query("DROP INDEX IF EXISTS raads_ranking")
            _ = try await database.query("ALTER TABLE raads_scores DROP COLUMN on_leaderboard")
        }
        _ = try await database.query("""
            CREATE INDEX IF NOT EXISTS raads_ranking
                ON raads_scores (guild_id, score DESC, length(user_id), user_id)
            """)
    }

}
