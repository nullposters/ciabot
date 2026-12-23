import Foundation
import Logging
import PostgresNIO

enum PostgreSQLStoreError: Error, LocalizedError, CustomStringConvertible {
    case connection, tlsConfiguration, schema, query, uncertainCommit

    var description: String {
        switch self {
        case .connection: "Could not connect to the PostgreSQL database."
        case .tlsConfiguration: "Could not load PostgreSQL TLS trust. Check the PEM in DB_CACERT or the file path in DB_SSLROOTCERT."
        case .schema: "Could not initialize the PostgreSQL schema."
        case .query: "The PostgreSQL operation failed."
        case .uncertainCommit: "The PostgreSQL commit could not be confirmed."
        }
    }
    var errorDescription: String? { description }
}

/// GuildStore reserves this session for the entire transaction, including cleanup.
actor PostgreSQLDatabase: StoreDatabase {
    private let configuration: PostgresConnection.Configuration
    private let schema: String
    private var connection: PostgresConnection?
    private var closed = false
    private static let logger = Logger(label: "ciabot.postgres", factory: { _ in SwiftLogNoOpLogHandler() })
    // Shared by every bot connection to this database, including schema migrations.
    private static let writeLock = 0x4349_4142_4F54

    private init(_ location: PostgreSQLConnection, schema: String) throws {
        guard schema.wholeMatch(of: #/[a-z][a-z0-9_]{0,62}/#) != nil,
              !schema.hasPrefix("pg_"), schema != "public", schema != "information_schema" else {
            throw PostgreSQLStoreError.schema
        }
        self.schema = schema
        let tls: PostgresConnection.Configuration.TLS
        switch location.sslMode {
        case .verifyFull, .require:
            do {
                var tlsConfiguration = TLSConfiguration.makeClientConfiguration()
                if location.sslMode == .require {
                    tlsConfiguration.certificateVerification = .none
                } else if let pem = location.caPEM {
                    tlsConfiguration.trustRoots = .certificates(try NIOSSLCertificate.fromPEMBytes(Array(pem.utf8)))
                } else if let path = location.caPath {
                    tlsConfiguration.trustRoots = .file(path)
                }
                tls = .require(try NIOSSLContext(configuration: tlsConfiguration))
            } catch {
                throw PostgreSQLStoreError.tlsConfiguration
            }
        case .disable: tls = .disable
        }
        var config = PostgresConnection.Configuration(host: location.host, port: location.port,
            username: location.username, password: location.password, database: location.database, tls: tls)
        config.options.connectTimeout = .seconds(5)
        config.options.additionalStartupParameters = [
            ("search_path", "\"\(schema)\", pg_temp"), ("lock_timeout", "5s"), ("statement_timeout", "15s"),
            // Release transaction locks if a disconnected client stops issuing commands.
            ("idle_in_transaction_session_timeout", "30s"),
        ]
        configuration = config
    }

    deinit {
        if let connection, !connection.isClosed {
            let closing: EventLoopFuture<Void> = connection.close()
            closing.whenComplete { [connection] _ in _ = connection.isClosed }
        }
    }

    /// Establish a session without reading or changing the schema.
    static func connect(_ location: PostgreSQLConnection, schema: String = "ciabot") async throws -> PostgreSQLDatabase {
        let database = try PostgreSQLDatabase(location, schema: schema)
        try await database.ensureConnected()
        return database
    }

    static func open(_ location: PostgreSQLConnection, schema: String = "ciabot") async throws -> PostgreSQLDatabase {
        let database = try await connect(location, schema: schema)
        do {
            try await database.migrate()
            return database
        } catch {
            try? await database.close()
            if error is CancellationError { throw CancellationError() }
            throw PostgreSQLStoreError.schema
        }
    }

    static func probe(_ location: PostgreSQLConnection, schema: String = "ciabot") async throws {
        let database = try await connect(location, schema: schema)
        do {
            try await database.begin(writing: false)
            _ = try await database.query("SELECT id FROM guilds LIMIT 1")
            try await database.commit()
        } catch {
            try? await database.close()
            throw error
        }
        try await database.close()
    }

    private func ensureConnected() async throws {
        guard !closed else { throw PostgreSQLStoreError.connection }
        if let connection, !connection.isClosed { return }
        do {
            connection = try await PostgreSQLTLS.connect(configuration, logger: Self.logger)
        } catch {
            try Task.checkCancellation()
            throw PostgreSQLStoreError.connection
        }
    }

    private func discardConnection() async throws {
        let old = connection
        connection = nil
        do { try await old?.close() } catch { throw PostgreSQLStoreError.connection }
    }

    func close() async throws {
        closed = true
        try await discardConnection()
    }

    func begin(writing: Bool) async throws {
        try Task.checkCancellation()
        try await ensureConnected()
        do {
            _ = try await execute(writing ? "BEGIN ISOLATION LEVEL READ COMMITTED READ WRITE" : "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY")
            if writing {
                // Acquire separately so the first state query takes a snapshot after the preceding writer commits.
                _ = try await execute("SELECT pg_catalog.pg_advisory_xact_lock($1)", [.integer(Self.writeLock)])
            }
            try Task.checkCancellation()
        } catch {
            try? await rollback()
            throw error
        }
    }

    func commit() async throws {
        try Task.checkCancellation()
        do {
            let result = try await execute("COMMIT")
            guard result.metadata.command == "COMMIT" else { throw PostgreSQLStoreError.query }
        } catch {
            try? await discardConnection()
            throw PostgreSQLStoreError.uncertainCommit
        }
    }

    func rollback() async throws {
        guard connection != nil else { return }
        do { _ = try await execute("ROLLBACK") }
        catch {
            try? await discardConnection()
            throw PostgreSQLStoreError.query
        }
    }

    /// Wait for all rows or retire the session at the deadline, including when the caller is cancelled.
    private func execute(_ sql: String, _ values: [StoreValue] = []) async throws -> PostgresQueryResult {
        guard let connection else { throw PostgreSQLStoreError.connection }
        var bindings = PostgresBindings(capacity: values.count)
        for value in values {
            switch value {
            case .text(let text): bindings.append(text)
            case .integer(let integer): bindings.append(Int64(integer))
            case .float(let double): bindings.append(double)
            }
        }
        let query = PostgresQuery(unsafeSQL: sql, binds: bindings)
        let future: EventLoopFuture<PostgresQueryResult> = Self.submitQuery(
            on: connection.eventLoop, isOpen: { !connection.isClosed }, onTimeout: {
                let closing: EventLoopFuture<Void> = connection.close()
                // Keep the connection alive through asynchronous channel shutdown.
                closing.whenComplete { [connection] _ in _ = connection.isClosed }
            }
        ) {
            connection.query(query, logger: Self.logger)
        }
        do {
            return try await future.get()
        } catch is QueryDeadlineExceeded {
            if self.connection === connection { self.connection = nil }
            throw PostgreSQLStoreError.query
        } catch let error as PostgreSQLStoreError {
            throw error
        } catch {
            throw PostgreSQLStoreError.query
        }
    }

    struct QueryDeadlineExceeded: Error {}

    static func submitQuery<Value: Sendable>(
        on eventLoop: any EventLoop, timeout: TimeAmount = .seconds(20),
        isOpen: @escaping @Sendable () -> Bool, onTimeout: @escaping @Sendable () -> Void,
        _ submit: @escaping @Sendable () -> EventLoopFuture<Value>
    ) -> EventLoopFuture<Value> {
        eventLoop.flatSubmit {
            // PostgresNIO does not observe failure of the outbound write if the channel is already closed.
            // On the channel's event loop the check and submission run in the same turn.
            guard isOpen() else { return eventLoop.makeFailedFuture(PostgreSQLStoreError.connection) }
            let promise = eventLoop.makePromise(of: Value.self)
            let pending = NIOLoopBoundBox<EventLoopPromise<Value>?>(promise, eventLoop: eventLoop)
            let deadline = eventLoop.scheduleTask(in: timeout) {
                guard let promise = pending.value else { return }
                // Closing can synchronously report a driver result. The deadline has already won.
                pending.value = nil
                onTimeout()
                promise.fail(QueryDeadlineExceeded())
            }
            submit().whenComplete { result in
                guard let promise = pending.value else { return }
                pending.value = nil
                deadline.cancel()
                promise.completeWith(result)
            }
            return promise.futureResult
        }
    }

    @discardableResult
    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        try Task.checkCancellation()
        let result = try await execute(sql, values)
        do {
            return try result.rows.map { row in
                var columns = [String: StoreValue]()
                for cell in row where cell.bytes != nil {
                    switch cell.dataType {
                    case .text, .varchar, .name: columns[cell.columnName] = .text(try cell.decode(String.self))
                    case .int2, .int4, .int8: columns[cell.columnName] = .integer(try cell.decode(Int.self))
                    case .float4, .float8: columns[cell.columnName] = .float(try cell.decode(Double.self))
                    default: throw PostgreSQLStoreError.query
                    }
                }
                return StoreRow(columns: columns)
            }
        } catch { throw PostgreSQLStoreError.query }
    }

    private func migrate() async throws {
        try await begin(writing: true)
        do {
            let ownership = try await query("""
                SELECT (pg_catalog.pg_get_userbyid(nspowner) = CURRENT_USER)::integer AS owned
                FROM pg_catalog.pg_namespace WHERE nspname = $1
                """, [.text(schema)])
            if let row = ownership.first {
                guard row.column("owned")?.integer == 1 else { throw PostgreSQLStoreError.schema }
            } else {
                // PostgreSQL cannot bind identifiers. The initializer validates the schema name.
                _ = try await execute("CREATE SCHEMA \"\(schema)\"")
            }
            let relations = try await query("""
                SELECT c.relname::text AS name FROM pg_catalog.pg_class c
                JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname = $1 AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
                """, [.text(schema)])
            if relations.isEmpty {
                _ = try await execute("CREATE TABLE schema_migrations (version integer PRIMARY KEY)")
            } else {
                guard relations.contains(where: { $0.column("name")?.string == "schema_migrations" }) else {
                    throw PostgreSQLStoreError.schema
                }
            }
            let ledger = try await query("SELECT version FROM schema_migrations ORDER BY version")
            guard ledger.count <= Self.migrations.count, relations.isEmpty || !ledger.isEmpty,
                  ledger.enumerated().allSatisfy({ $0.element.column("version")?.integer == $0.offset + 1 }) else {
                throw PostgreSQLStoreError.schema
            }
            for (index, statements) in Self.migrations.enumerated().dropFirst(ledger.count) {
                for statement in statements { _ = try await execute(statement) }
                _ = try await execute("INSERT INTO schema_migrations (version) VALUES ($1)", [.integer(index + 1)])
            }
            try await commit()
        } catch {
            try? await rollback()
            throw error
        }
    }

    private static let migrations = [[
        """
        CREATE TABLE guilds (
            id text COLLATE "C" PRIMARY KEY, settings text NOT NULL)
        """,
        """
        CREATE TABLE tallies (
            position bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
            guild_id text COLLATE "C" NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
            name text COLLATE "C" NOT NULL, definition text NOT NULL, generation text NOT NULL,
            UNIQUE (guild_id, name))
        """,
        """
        CREATE TABLE tally_counts (
            guild_id text COLLATE "C" NOT NULL, tally_name text COLLATE "C" NOT NULL,
            author_id text COLLATE "C" NOT NULL, total text COLLATE "C" NOT NULL CHECK (total ~ '^[1-9][0-9]*$'),
            last_counted_at double precision NOT NULL, PRIMARY KEY (guild_id, tally_name, author_id),
            FOREIGN KEY (guild_id, tally_name) REFERENCES tallies(guild_id, name) ON DELETE CASCADE)
        """,
        """
        CREATE TABLE dossier_people (
            guild_id text COLLATE "C" NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
            user_id text COLLATE "C" NOT NULL, enlisted double precision NOT NULL, generation text NOT NULL,
            PRIMARY KEY (guild_id, user_id))
        """,
        """
        CREATE TABLE dossier_days (
            guild_id text COLLATE "C" NOT NULL, user_id text COLLATE "C" NOT NULL,
            day bigint NOT NULL, totals text NOT NULL, PRIMARY KEY (guild_id, user_id, day),
            FOREIGN KEY (guild_id, user_id) REFERENCES dossier_people(guild_id, user_id) ON DELETE CASCADE)
        """,
        """
        CREATE TABLE raads_scores (
            guild_id text COLLATE "C" NOT NULL, user_id text COLLATE "C" NOT NULL,
            score integer NOT NULL CHECK (score BETWEEN 0 AND 240), PRIMARY KEY (guild_id, user_id))
        """,
    ], [
        """
        CREATE INDEX tally_ranking ON tally_counts (
            guild_id, tally_name, length(total) DESC, total DESC, last_counted_at, length(author_id), author_id)
        """,
        "CREATE INDEX dossier_expiry ON dossier_days (day)",
        "CREATE INDEX raads_ranking ON raads_scores (guild_id, score DESC, length(user_id), user_id)",
    ], [
        """
        CREATE TABLE sync_cursor (
            guild text COLLATE "C" NOT NULL, channel text COLLATE "C" NOT NULL,
            message text COLLATE "C" NOT NULL, PRIMARY KEY (guild, channel))
        """,
        """
        CREATE TABLE sync_seen (
            guild text COLLATE "C" NOT NULL, kind text COLLATE "C" NOT NULL,
            message text COLLATE "C" NOT NULL, seen_at double precision NOT NULL,
            pending_item text COLLATE "C", displaced integer NOT NULL DEFAULT 0,
            PRIMARY KEY (guild, kind, message))
        """,
        "CREATE INDEX sync_pending ON sync_seen (guild, pending_item) WHERE pending_item IS NOT NULL",
        "CREATE INDEX sync_expiry ON sync_seen (seen_at)",
        """
        CREATE TABLE sync_versions (
            guild text COLLATE "C" NOT NULL, item text COLLATE "C" NOT NULL,
            message text COLLATE "C" NOT NULL, position integer NOT NULL,
            PRIMARY KEY (guild, item))
        """,
    ], [
        """
        CREATE TABLE sync_channel_items (
            guild_id text COLLATE "C" NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
            item text COLLATE "C" NOT NULL, PRIMARY KEY (guild_id, item))
        """,
        """
        INSERT INTO sync_channel_items (guild_id, item)
        SELECT guild_id, 'dossier:' || user_id FROM dossier_people WHERE guild_id IN (SELECT guild FROM sync_cursor)
        UNION ALL
        SELECT guild_id, 'counts:' || name FROM tallies WHERE guild_id IN (SELECT guild FROM sync_cursor)
        """,
    ], [
        "ALTER TABLE sync_seen ADD COLUMN pending_count_author text COLLATE \"C\"",
        "ALTER TABLE sync_seen ADD COLUMN pending_count_at double precision",
    ], [
        """
        CREATE TABLE sync_deferred_tally_counts (
            guild_id text COLLATE "C" NOT NULL, item text COLLATE "C" NOT NULL, author_id text COLLATE "C" NOT NULL,
            total text COLLATE "C" NOT NULL CHECK (total ~ '^[1-9][0-9]*$'), last_counted_at double precision NOT NULL,
            PRIMARY KEY (guild_id, item, author_id),
            FOREIGN KEY (guild_id, item) REFERENCES sync_channel_items(guild_id, item) ON DELETE CASCADE)
        """,
    ] + StoreSession.migrateDeferredTallyCredits]
}
