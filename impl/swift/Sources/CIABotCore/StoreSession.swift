import Foundation

enum StoreValue: Sendable {
    case text(String)
    case integer(Int)
    case float(Double)

    var string: String? {
        guard case .text(let value) = self else { return nil }
        return value
    }

    var integer: Int? {
        guard case .integer(let value) = self else { return nil }
        return value
    }

    var double: Double? {
        switch self {
        case .float(let value): value
        case .integer(let value): Double(value)
        case .text: nil
        }
    }
}

struct StoreRow: Sendable {
    let columns: [String: StoreValue]

    func column(_ name: String) -> StoreValue? { columns[name] }
}

protocol StoreDatabase: Sendable {
    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow]
    func begin(writing: Bool) async throws
    func commit() async throws
    func rollback() async throws
    func close() async throws
}

extension StoreDatabase {
    @discardableResult
    func query(_ sql: String) async throws -> [StoreRow] {
        try await query(sql, [])
    }
}

/// Typed operations on a reserved database connection. The two engines share
/// the statements whose SQL and parameter semantics are identical.
struct StoreSession: Sendable {
    let database: any StoreDatabase

    struct Tally: Sendable {
        let definition: TallyDefinition
        let generation: String
    }

    func settings(for guild: UInt64) async throws -> GuildSettings? {
        let rows = try await database.query("SELECT settings FROM guilds WHERE id = $1", [.id(guild)])
        return try rows.first.map { try $0.decode("settings") }
    }

    func insertGuild(_ guild: UInt64, settings: GuildSettings) async throws {
        _ = try await database.query("INSERT INTO guilds (id, settings) VALUES ($1, $2)",
                                     [.id(guild), try .json(settings)])
    }

    func saveSettings(_ settings: GuildSettings, for guild: UInt64) async throws {
        _ = try await database.query("UPDATE guilds SET settings = $1 WHERE id = $2",
                                     [try .json(settings), .id(guild)])
    }

    func tallies(for guild: UInt64) async throws -> [Tally] {
        let rows = try await database.query("""
            SELECT definition, generation FROM tallies WHERE guild_id = $1 ORDER BY position
            """, [.id(guild)])
        return try rows.map(Self.tally)
    }

    func tally(_ name: String, for guild: UInt64) async throws -> Tally? {
        let rows = try await database.query("""
            SELECT definition, generation FROM tallies WHERE guild_id = $1 AND name = $2
            """, [.id(guild), .text(name)])
        return try rows.first.map(Self.tally)
    }

    private static func tally(_ row: StoreRow) throws -> Tally {
        guard let generation = row.column("generation")?.string else { throw GuildStore.StoreError.invalidStoredValue }
        return Tally(definition: try row.decode("definition"), generation: generation)
    }

    func insertTally(_ tally: TallyDefinition, for guild: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO tallies (guild_id, name, definition, generation) VALUES ($1, $2, $3, $4)
            """, [.id(guild), .text(tally.name), try .json(tally), .text(UUID().uuidString)])
    }

    func reorderTally(_ tally: TallyDefinition, for guild: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO tallies (guild_id, name, definition, generation) VALUES ($1, $2, $3, $4)
            ON CONFLICT (guild_id, name) DO UPDATE
            SET position = excluded.position, definition = excluded.definition
            """, [.id(guild), .text(tally.name), try .json(tally), .text(UUID().uuidString)])
    }

    func updateTally(_ tally: TallyDefinition, for guild: UInt64) async throws {
        _ = try await database.query("UPDATE tallies SET definition = $1 WHERE guild_id = $2 AND name = $3",
                                     [try .json(tally), .id(guild), .text(tally.name)])
    }

    @discardableResult
    func deleteTally(_ name: String, for guild: UInt64) async throws -> Bool {
        try await !database.query("DELETE FROM tallies WHERE guild_id = $1 AND name = $2 RETURNING name",
                                  [.id(guild), .text(name)]).isEmpty
    }

    func resetTally(_ name: String, for guild: UInt64) async throws {
        _ = try await database.query("DELETE FROM tally_counts WHERE guild_id = $1 AND tally_name = $2",
                                     [.id(guild), .text(name)])
    }

    func count(for key: TallyCount.Key) async throws -> TallyCount? {
        let rows = try await database.query("""
            SELECT total, last_counted_at FROM tally_counts WHERE guild_id = $1 AND tally_name = $2 AND author_id = $3
            """, [.id(key.guildID), .text(key.tallyName), .id(key.originalAuthorID)])
        return try rows.first.map(Self.count)
    }

    func saveCount(_ count: TallyCount, for key: TallyCount.Key) async throws {
        _ = try await database.query("""
            INSERT INTO tally_counts (guild_id, tally_name, author_id, total, last_counted_at)
            VALUES ($1, $2, $3, $4, $5)
            ON CONFLICT (guild_id, tally_name, author_id) DO UPDATE SET
                total = excluded.total, last_counted_at = excluded.last_counted_at
            """, [.id(key.guildID), .text(key.tallyName), .id(key.originalAuthorID), .id(count.total),
                  .float(count.lastCountedAt.timeIntervalSinceReferenceDate)])
    }

    /// The caller holds the write transaction across the reset and all inserts.
    func replaceCounts(_ counts: [UInt64: TallyCount], for name: String, guild: UInt64) async throws {
        try await resetTally(name, for: guild)
        let rows = counts.sorted { $0.key < $1.key }
        // Two shared bindings and three per row fit even SQLite's older 999-variable limit.
        let batchSize = 300
        for start in stride(from: 0, to: rows.count, by: batchSize) {
            try Task.checkCancellation()
            let batch = rows[start..<min(start + batchSize, rows.count)]
            var bindings: [StoreValue] = [.id(guild), .text(name)]
            bindings.reserveCapacity(2 + batch.count * 3)
            let placeholders = batch.map { user, count in
                let first = bindings.count + 1
                bindings.append(.id(user))
                bindings.append(.id(count.total))
                bindings.append(.float(count.lastCountedAt.timeIntervalSinceReferenceDate))
                return "($1, $2, $\(first), $\(first + 1), $\(first + 2))"
            }.joined(separator: ", ")
            _ = try await database.query("""
                INSERT INTO tally_counts (guild_id, tally_name, author_id, total, last_counted_at)
                VALUES \(placeholders)
                """, bindings)
        }
    }

    func rankedCounts(_ name: String, for guild: UInt64, excluding users: [UInt64] = [], limit: Int? = nil) async throws
        -> [(userID: UInt64, count: TallyCount)] {
        var bindings: [StoreValue] = [.id(guild), .text(name)]
        let placeholders = users.indices.map { "$\($0 + 3)" }.joined(separator: ",")
        let filter = users.isEmpty ? "" : "AND author_id NOT IN (\(placeholders))"
        bindings += users.map(StoreValue.id)
        var sql = """
            SELECT author_id, total, last_counted_at FROM tally_counts
            WHERE guild_id = $1 AND tally_name = $2 \(filter)
            ORDER BY length(total) DESC, total DESC, last_counted_at, length(author_id), author_id
            """
        if let limit {
            bindings.append(.integer(limit))
            sql += " LIMIT $\(bindings.count)"
        }
        return try await database.query(sql, bindings).map { row in
            (try row.id("author_id"), try Self.count(row))
        }
    }

    private static func count(_ row: StoreRow) throws -> TallyCount {
        guard let timestamp = row.column("last_counted_at")?.double, timestamp.isFinite else {
            throw GuildStore.StoreError.invalidStoredValue
        }
        return TallyCount(total: try row.id("total"), lastCountedAt: Date(timeIntervalSinceReferenceDate: timestamp))
    }

    func enlistedCount(for guild: UInt64) async throws -> Int {
        let rows = try await database.query("SELECT count(*) AS n FROM dossier_people WHERE guild_id = $1", [.id(guild)])
        guard let n = rows.first?.column("n")?.integer else { throw GuildStore.StoreError.invalidStoredValue }
        return n
    }

    func insertPerson(_ person: DossierEnlistment) async throws -> Bool {
        let rows = try await database.query("""
            INSERT INTO dossier_people (guild_id,user_id,enlisted,generation) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild_id,user_id) DO NOTHING RETURNING user_id
            """, [.id(person.guild), .id(person.user), .float(person.enlistedAt.timeIntervalSince1970),
                  .text(person.generation)])
        return !rows.isEmpty
    }

    func deletePerson(guild: UInt64, user: UInt64) async throws -> Bool {
        try await !database.query("DELETE FROM dossier_people WHERE guild_id = $1 AND user_id = $2 RETURNING user_id",
                                  [.id(guild), .id(user)]).isEmpty
    }

    func person(guild: UInt64, user: UInt64) async throws -> DossierEnlistment? {
        let rows = try await database.query("""
            SELECT enlisted, generation FROM dossier_people WHERE guild_id = $1 AND user_id = $2
            """, [.id(guild), .id(user)])
        guard let row = rows.first else { return nil }
        guard let generation = row.column("generation")?.string else { throw GuildStore.StoreError.invalidStoredValue }
        return try DossierEnlistment(guild: guild, user: user, generation: generation, enlistedAt: row.enlistedAt())
    }

    func people(for guild: UInt64) async throws -> [(user: UInt64, enlistedAt: Date)] {
        try await database.query("SELECT user_id, enlisted FROM dossier_people WHERE guild_id = $1", [.id(guild)])
            .map { try ($0.id("user_id"), $0.enlistedAt()) }
    }

    func days(guild: UInt64, user: UInt64, from: Int, through: Int) async throws -> [Int: DossierTotals] {
        let rows = try await database.query("""
            SELECT day,totals FROM dossier_days WHERE guild_id = $1 AND user_id = $2 AND day BETWEEN $3 AND $4
            """, [.id(guild), .id(user), .integer(from), .integer(through)])
        var result: [Int: DossierTotals] = [:]
        for row in rows {
            guard let day = row.column("day")?.integer, day >= 0 else { throw GuildStore.StoreError.invalidStoredValue }
            result[day] = try row.decode("totals")
        }
        return result
    }

    func topTally(for guild: UInt64, user: UInt64) async throws -> (name: String, count: UInt64)? {
        let rows = try await database.query("""
            SELECT tally_name,total FROM tally_counts WHERE guild_id = $1 AND author_id = $2
            ORDER BY length(total) DESC, total DESC, tally_name LIMIT 1
            """, [.id(guild), .id(user)])
        guard let row = rows.first else { return nil }
        guard let name = row.column("tally_name")?.string,
              let count = row.column("total")?.string.flatMap(UInt64.init) else {
            throw GuildStore.StoreError.invalidStoredValue
        }
        return (name, count)
    }

    func saveDay(guild: UInt64, user: UInt64, day: Int, totals: DossierTotals) async throws {
        _ = try await database.query("""
            INSERT INTO dossier_days (guild_id,user_id,day,totals) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild_id,user_id,day) DO UPDATE SET totals = excluded.totals
            """, [.id(guild), .id(user), .integer(day), try .json(totals)])
    }

    func pruneDays(before oldest: Int) async throws {
        _ = try await database.query("DELETE FROM dossier_days WHERE day < $1", [.integer(oldest)])
    }

    func raadsScore(for guild: UInt64, user: UInt64) async throws -> Int? {
        let rows = try await database.query("SELECT score FROM raads_scores WHERE guild_id = $1 AND user_id = $2",
                                            [.id(guild), .id(user)])
        return try rows.first.map(Self.score)
    }

    func saveRaadsScore(_ score: Int, for guild: UInt64, user: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO raads_scores (guild_id, user_id, score) VALUES ($1, $2, $3)
            ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score
            """, [.id(guild), .id(user), .integer(score)])
    }

    func rankedRaadsScores(for guild: UInt64, limit: Int? = nil) async throws -> [(user: UInt64, score: Int)] {
        // Length then digits gives numeric order over the full unsigned range.
        var sql = """
            SELECT user_id, score FROM raads_scores WHERE guild_id = $1
            ORDER BY score DESC, length(user_id), user_id
            """
        var bindings: [StoreValue] = [.id(guild)]
        if let limit {
            sql += " LIMIT $2"
            bindings.append(.integer(limit))
        }
        return try await database.query(sql, bindings).map { try ($0.id("user_id"), Self.score($0)) }
    }

    private static func score(_ row: StoreRow) throws -> Int {
        guard let score = row.column("score")?.integer, RaadsCommands.scores.contains(score) else {
            throw GuildStore.StoreError.invalidStoredValue
        }
        return score
    }

    func deleteRaadsScore(for guild: UInt64, user: UInt64) async throws -> Bool {
        try await !database.query("DELETE FROM raads_scores WHERE guild_id = $1 AND user_id = $2 RETURNING user_id",
                                  [.id(guild), .id(user)]).isEmpty
    }
}

private extension StoreValue {
    static func id(_ value: UInt64) -> StoreValue { .text(String(value)) }

    static func json(_ value: some Encodable) throws -> StoreValue {
        .text(String(decoding: try JSONEncoder().encode(value), as: UTF8.self))
    }
}

private extension StoreRow {
    func decode<Value: Decodable>(_ name: String) throws -> Value {
        guard let json = column(name)?.string else { throw GuildStore.StoreError.invalidStoredValue }
        return try JSONDecoder().decode(Value.self, from: Data(json.utf8))
    }

    func id(_ name: String) throws -> UInt64 {
        guard let raw = column(name)?.string, let value = UInt64(raw), value > 0, String(value) == raw else {
            throw GuildStore.StoreError.invalidStoredValue
        }
        return value
    }

    func enlistedAt() throws -> Date {
        guard let time = column("enlisted")?.double, time.isFinite, time >= 0 else {
            throw GuildStore.StoreError.invalidStoredValue
        }
        return Date(timeIntervalSince1970: time)
    }
}
