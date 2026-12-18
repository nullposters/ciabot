import Foundation

package enum SQLiteToPostgreSQL {
    package enum Failure: Error, CustomStringConvertible {
        case source, destinationConnection, destinationTLS, destinationSchema, destinationTransaction, destinationNotEmpty, copy, uncertainCommit

        package var description: String {
            switch self {
            case .source: "Could not read the Swift SQLite database. Check the path and source schema."
            case .destinationConnection: "Could not connect to PostgreSQL. Check the endpoint, TLS trust, credentials and database name."
            case .destinationTLS: "Could not load PostgreSQL TLS trust. Check the PEM in DB_CACERT or the file path in DB_SSLROOTCERT."
            case .destinationSchema: "Connected to PostgreSQL, but could not initialize its schema. The database role must own the ciabot schema or have permission to create it if it is missing."
            case .destinationTransaction: "Could not start the PostgreSQL copy transaction. Check whether another writer is active."
            case .destinationNotEmpty: "The PostgreSQL destination already contains bot data. Use an empty database."
            case .copy: "The migration failed and the data copy was rolled back."
            case .uncertainCommit: "PostgreSQL did not confirm the commit. Inspect the destination before retrying."
            }
        }
    }

    // Foreign-key parents precede their children. Tally positions are generated
    // in the destination in source order, so later tallies still append normally.
    private static let tables = [
        Table("guilds", "id,settings"),
        Table("tallies", "guild_id,name,definition,generation"),
        Table("tally_counts", "guild_id,tally_name,author_id,total,last_counted_at"),
        Table("dossier_people", "guild_id,user_id,enlisted,generation"),
        Table("dossier_days", "guild_id,user_id,day,totals"),
        Table("raads_scores", "guild_id,user_id,score"),
    ]

    package static func copy(sourcePath: String, destination: PostgreSQLConnection) async throws -> Int {
        try await copy(sourcePath: sourcePath, destination: destination, schema: "ciabot")
    }

    static func copy(sourcePath: String, destination: PostgreSQLConnection, schema: String) async throws -> Int {
        let source: SQLiteStoreDatabase
        do { source = try await SQLiteStoreDatabase.openReadOnly(path: sourcePath) }
        catch { throw Failure.source }
        let destinationDatabase: PostgreSQLDatabase
        do {
            try await source.begin(writing: false)
            // Pin the source snapshot and check all expected tables before opening PostgreSQL.
            for table in tables {
                _ = try await source.query(table.select + " LIMIT 0")
            }
        } catch {
            try? await source.close()
            throw Failure.source
        }
        do { destinationDatabase = try await PostgreSQLDatabase.open(destination, schema: schema) }
        catch {
            try? await source.close()
            if let failure = error as? PostgreSQLStoreError {
                switch failure {
                case .connection: throw Failure.destinationConnection
                case .tlsConfiguration: throw Failure.destinationTLS
                default: break
                }
            }
            throw Failure.destinationSchema
        }
        do {
            let count = try await copy(from: source, to: destinationDatabase)
            try? await source.close()
            try? await destinationDatabase.close()
            return count
        } catch {
            try? await source.close()
            try? await destinationDatabase.close()
            throw error
        }
    }

    private static func copy(from source: SQLiteStoreDatabase, to destination: PostgreSQLDatabase) async throws -> Int {
        do { try await destination.begin(writing: true) }
        catch { throw Failure.destinationTransaction }
        do {
            for table in tables {
                guard try await destination.query("SELECT 1 FROM \(table.name) LIMIT 1").isEmpty else {
                    throw Failure.destinationNotEmpty
                }
            }
            var count = 0
            for table in tables {
                count += try await copy(table, from: source, to: destination)
            }
            try await source.commit()
            try await destination.commit()
            return count
        } catch {
            try? await destination.rollback()
            if let failure = error as? Failure { throw failure }
            if let failure = error as? PostgreSQLStoreError, case .uncertainCommit = failure {
                throw Failure.uncertainCommit
            }
            throw Failure.copy
        }
    }

    private static func copy(_ table: Table, from source: SQLiteStoreDatabase, to destination: PostgreSQLDatabase)
        async throws -> Int {
        var count = 0
        var lastRowID: Int?
        while true {
            // SQLite stores these six tables with rowids. For tallies the rowid
            // is the position, so this also preserves the relative order.
            let rows: [StoreRow]
            if let lastRowID {
                rows = try await source.query(table.select + " WHERE rowid > $1 ORDER BY rowid LIMIT 512", [.integer(lastRowID)])
            } else {
                rows = try await source.query(table.select + " ORDER BY rowid LIMIT 512")
            }
            guard let last = rows.last else { return count }
            guard let cursor = last.column("migration_rowid")?.integer else { throw Failure.source }
            for row in rows {
                let values = try table.columns.map { column in
                    guard let value = row.column(column) else { throw Failure.source }
                    return value
                }
                _ = try await destination.query(table.insert, values)
            }
            count += rows.count
            lastRowID = cursor
        }
    }

    private struct Table {
        let name: String
        let columns: [String]
        let select: String
        let insert: String

        init(_ name: String, _ fields: String) {
            self.name = name
            columns = fields.components(separatedBy: ",")
            select = "SELECT rowid AS migration_rowid, \(fields) FROM \(name)"
            let binds = columns.indices.map { "$\($0 + 1)" }.joined(separator: ",")
            insert = "INSERT INTO \(name) (\(fields)) VALUES (\(binds))"
        }
    }
}
