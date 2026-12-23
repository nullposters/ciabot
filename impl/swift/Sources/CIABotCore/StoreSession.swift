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

    // At most two shared bindings and three per row fit even SQLite's older 999-variable limit.
    private static let importBatchSize = 300

    static func importBatches<Row>(_ rows: [Row]) -> some Sequence<ArraySlice<Row>> {
        stride(from: 0, to: rows.count, by: importBatchSize).lazy.map { start in
            rows[start..<min(start + importBatchSize, rows.count)]
        }
    }

    /// All identifiers and conflict clauses are fixed by the caller. Build placeholders
    /// and bind shared values once, even when every row uses them.
    private func insertBatch<Rows: Collection>(
        _ rows: Rows, into tableAndColumns: String, sharing shared: [StoreValue],
        onConflict: String = "", values: (Rows.Element) throws -> [StoreValue]
    ) async throws {
        guard !rows.isEmpty else { return }
        try Task.checkCancellation()
        let sharedPlaceholders = shared.indices.map { "$\($0 + 1)" }
        var bindings = shared
        bindings.reserveCapacity(shared.count + rows.count * 3)
        let placeholders = try rows.map { row in
            let start = bindings.count
            bindings += try values(row)
            let rowPlaceholders = (start..<bindings.count).map { "$\($0 + 1)" }
            return "(" + (sharedPlaceholders + rowPlaceholders).joined(separator: ", ") + ")"
        }.joined(separator: ", ")
        _ = try await database.query("INSERT INTO \(tableAndColumns) VALUES \(placeholders) \(onConflict)", bindings)
    }

    private static func userBatch(_ users: [UInt64], guild: UInt64) -> (placeholders: String, bindings: [StoreValue]) {
        (users.indices.map { "$\($0 + 2)" }.joined(separator: ", "), [.id(guild)] + users.map(StoreValue.id))
    }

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

    /// Replacements can remove a locally accepted count until its event appears in history.
    /// Its timestamp still participates in the cooldown check while the credit awaits replay.
    func countForCooldown(for key: TallyCount.Key) async throws -> (count: TallyCount?, lastDisplacedCreditAt: Date?) {
        let rows = try await database.query("""
            SELECT total, last_counted_at, last_displaced_at FROM (
                SELECT MAX(pending_count_at) AS last_displaced_at FROM sync_seen
                WHERE guild = $1 AND pending_item = $2 AND pending_count_author = $3 AND displaced = 1
            ) pending
            LEFT JOIN tally_counts ON guild_id = $1 AND tally_name = $4 AND author_id = $3
            """, [.id(key.guildID), .text("counts:" + key.tallyName), .id(key.originalAuthorID), .text(key.tallyName)])
        guard let row = rows.first else { throw GuildStore.StoreError.invalidStoredValue }
        let count = row.column("total") == nil ? nil : try Self.count(row)
        let lastDisplacedCreditAt = row.column("last_displaced_at")?.double.map(Date.init(timeIntervalSinceReferenceDate:))
        return (count, lastDisplacedCreditAt)
    }

    /// A local replacement ends the cooldown for earlier local credits, even while they await replay.
    func clearPendingTallyCooldowns(_ name: String, guild: UInt64) async throws {
        _ = try await database.query("""
            UPDATE sync_seen SET pending_count_author = NULL, pending_count_at = NULL
            WHERE guild = $1 AND pending_item = $2 AND pending_count_author IS NOT NULL
            """, [.id(guild), .text("counts:" + name)])
    }

    func rememberPendingTallyCredit(_ key: TallyCount.Key, message: UInt64, at: Date, now: Date) async throws -> Bool {
        let rows = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at,pending_item,pending_count_author,pending_count_at)
            VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING RETURNING message
            """, [.id(key.guildID), .text("count:" + key.tallyName), .id(message), .float(now.timeIntervalSince1970),
                  .text("counts:" + key.tallyName), .id(key.originalAuthorID), .float(at.timeIntervalSinceReferenceDate)])
        return !rows.isEmpty
    }

    // Prior schemas kept deferred peer credits as payloads on the source receipts.
    static let migrateDeferredTallyCredits = [
        """
        INSERT INTO sync_deferred_tally_counts (guild_id, item, author_id, total, last_counted_at)
        SELECT items.guild_id, items.item, seen.pending_count_author, CAST(COUNT(*) AS TEXT), MAX(seen.pending_count_at)
        FROM sync_seen seen JOIN sync_channel_items items
            ON items.guild_id = seen.guild AND items.item = 'counts:' || substr(seen.kind, 7)
        WHERE seen.kind LIKE 'count:%' AND seen.pending_item IS NULL AND seen.pending_count_author IS NOT NULL
        GROUP BY items.guild_id, items.item, seen.pending_count_author
        """,
        """
        UPDATE sync_seen SET pending_count_author = NULL, pending_count_at = NULL
        WHERE kind LIKE 'count:%' AND pending_item IS NULL AND pending_count_author IS NOT NULL
        """,
    ]

    func deferredTallyCount(for key: TallyCount.Key) async throws -> TallyCount? {
        let rows = try await database.query("""
            SELECT total, last_counted_at FROM sync_deferred_tally_counts
            WHERE guild_id = $1 AND item = $2 AND author_id = $3
            """, [.id(key.guildID), .text("counts:" + key.tallyName), .id(key.originalAuthorID)])
        return try rows.first.map(Self.count)
    }

    func saveDeferredTallyCount(_ count: TallyCount, for key: TallyCount.Key) async throws {
        _ = try await database.query("""
            INSERT INTO sync_deferred_tally_counts (guild_id, item, author_id, total, last_counted_at)
            VALUES ($1, $2, $3, $4, $5)
            ON CONFLICT (guild_id, item, author_id) DO UPDATE SET
                total = excluded.total, last_counted_at = excluded.last_counted_at
            """, [.id(key.guildID), .text("counts:" + key.tallyName), .id(key.originalAuthorID), .id(count.total),
                  .float(count.lastCountedAt.timeIntervalSinceReferenceDate)])
    }

    func replaceDeferredTallyCounts(_ counts: [UInt64: TallyCount], for name: String, guild: UInt64) async throws {
        let item = "counts:" + name
        try await clearDeferredTallyCounts(item: item, guild: guild)
        for batch in Self.importBatches(counts.sorted { $0.key < $1.key }) {
            try await insertBatch(batch, into: "sync_deferred_tally_counts (guild_id, item, author_id, total, last_counted_at)",
                                  sharing: [.id(guild), .text(item)]) { user, count in
                [.id(user), .id(count.total), .float(count.lastCountedAt.timeIntervalSinceReferenceDate)]
            }
        }
    }

    /// Installing the tally moves its accepted channel counts to the live store.
    func restoreDeferredTallyCounts(_ name: String, guild: UInt64) async throws {
        let item = "counts:" + name
        _ = try await database.query("""
            INSERT INTO tally_counts (guild_id, tally_name, author_id, total, last_counted_at)
            SELECT guild_id, $1, author_id, total, last_counted_at FROM sync_deferred_tally_counts
            WHERE guild_id = $2 AND item = $3
            """, [.text(name), .id(guild), .text(item)])
        try await clearDeferredTallyCounts(item: item, guild: guild)
    }

    private func clearDeferredTallyCounts(item: String, guild: UInt64) async throws {
        _ = try await database.query("DELETE FROM sync_deferred_tally_counts WHERE guild_id = $1 AND item = $2",
                                     [.id(guild), .text(item)])
    }

    func clearDeferredTallyCounts(guild: UInt64, keeping keys: Set<String>) async throws {
        if keys.isEmpty {
            _ = try await database.query("DELETE FROM sync_deferred_tally_counts WHERE guild_id = $1", [.id(guild)])
            return
        }
        let rows = try await database.query("""
            SELECT DISTINCT item FROM sync_deferred_tally_counts WHERE guild_id = $1
            """, [.id(guild)])
        for item in rows.compactMap({ $0.column("item")?.string }) where !keys.contains(item) {
            try await clearDeferredTallyCounts(item: item, guild: guild)
        }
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
        for batch in Self.importBatches(counts.sorted { $0.key < $1.key }) {
            try await insertBatch(batch, into: "tally_counts (guild_id, tally_name, author_id, total, last_counted_at)",
                                  sharing: [.id(guild), .text(name)]) { user, count in
                [.id(user), .id(count.total), .float(count.lastCountedAt.timeIntervalSinceReferenceDate)]
            }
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

    /// An enlistment without days keeps existing activity. A changed timestamp invalidates queued consent.
    func syncEnlistment(_ person: DossierEnlistment) async throws {
        _ = try await database.query("""
            INSERT INTO dossier_people (guild_id,user_id,enlisted,generation) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild_id,user_id) DO UPDATE
            SET enlisted = excluded.enlisted, generation = excluded.generation
            WHERE dossier_people.enlisted != excluded.enlisted
            """, [.id(person.guild), .id(person.user), .float(person.enlistedAt.timeIntervalSince1970),
                  .text(person.generation)])
    }

    func deletePerson(guild: UInt64, user: UInt64, now: Date) async throws -> Bool {
        let rows = try await database.query("DELETE FROM dossier_people WHERE guild_id = $1 AND user_id = $2 RETURNING generation",
                                            [.id(guild), .id(user)])
        guard let row = rows.first else { return false }
        try await withdrawDossierGeneration(row, guild: guild, user: user, now: now)
        return true
    }

    private func withdrawDossierGeneration(_ row: StoreRow, guild: UInt64, user: UInt64, now: Date) async throws {
        guard let token = row.column("generation")?.string, let generation = DossierEnlistment.syncGeneration(in: token) else { return }
        _ = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild,kind,message) DO UPDATE SET seen_at = excluded.seen_at
            """, [.id(guild), .text("withdrawn-dossier:" + generation.uuidString), .id(user), .float(now.timeIntervalSince1970)])
    }

    func person(guild: UInt64, user: UInt64) async throws -> DossierEnlistment? {
        let rows = try await database.query("""
            SELECT enlisted, generation FROM dossier_people WHERE guild_id = $1 AND user_id = $2
            """, [.id(guild), .id(user)])
        return try rows.first.map { try Self.person($0, guild: guild, user: user) }
    }

    func people(for users: [UInt64], guild: UInt64) async throws -> [UInt64: DossierEnlistment] {
        guard !users.isEmpty else { return [:] }
        let (placeholders, bindings) = Self.userBatch(users, guild: guild)
        let rows = try await database.query("""
            SELECT user_id, enlisted, generation FROM dossier_people WHERE guild_id = $1 AND user_id IN (\(placeholders))
            """, bindings)
        return try Dictionary(uniqueKeysWithValues: rows.map { row in
            let user = try row.id("user_id")
            return (user, try Self.person(row, guild: guild, user: user))
        })
    }

    private static func person(_ row: StoreRow, guild: UInt64, user: UInt64) throws -> DossierEnlistment {
        guard let generation = row.column("generation")?.string else { throw GuildStore.StoreError.invalidStoredValue }
        return try DossierEnlistment(guild: guild, user: user, generation: generation, enlistedAt: row.enlistedAt())
    }

    func people(for guild: UInt64) async throws -> [(user: UInt64, enlistedAt: Date)] {
        try await database.query("SELECT user_id, enlisted FROM dossier_people WHERE guild_id = $1", [.id(guild)])
            .map { try ($0.id("user_id"), $0.enlistedAt()) }
    }

    // A local edit can change the visible definitions before its declaration reaches the channel.
    func channelHas(_ key: String, guild: UInt64) async throws -> Bool {
        try await !database.query("""
            SELECT 1 FROM sync_channel_items WHERE guild_id = $1 AND item = $2
            """, [.id(guild), .text(key)]).isEmpty
    }

    func channelItems(_ keys: [String], guild: UInt64) async throws -> Set<String> {
        var present = Set<String>()
        for batch in Self.importBatches(keys) {
            try Task.checkCancellation()
            let placeholders = (2...batch.count + 1).map { "$\($0)" }.joined(separator: ", ")
            let rows = try await database.query("""
                SELECT item FROM sync_channel_items WHERE guild_id = $1 AND item IN (\(placeholders))
                """, [.id(guild)] + batch.map(StoreValue.text))
            present.formUnion(rows.compactMap { $0.column("item")?.string })
        }
        return present
    }

    func saveChannelItems(_ keys: [String], present: Bool, guild: UInt64) async throws {
        for batch in Self.importBatches(keys) {
            if present {
                try await insertBatch(batch, into: "sync_channel_items (guild_id,item)", sharing: [.id(guild)],
                                      onConflict: "ON CONFLICT DO NOTHING") { [.text($0)] }
            } else {
                let placeholders = (2...batch.count + 1).map { "$\($0)" }.joined(separator: ", ")
                _ = try await database.query("""
                    DELETE FROM sync_channel_items WHERE guild_id = $1 AND item IN (\(placeholders))
                    """, [.id(guild)] + batch.map(StoreValue.text))
            }
        }
    }

    @discardableResult
    func replaceChannelItems(_ prefix: String, keys: Set<String>, guild: UInt64, newer: Set<String> = []) async throws -> Set<String> {
        let rows = try await database.query("""
            SELECT item FROM sync_channel_items WHERE guild_id = $1 AND item LIKE $2
            """, [.id(guild), .text(prefix + "%")])
        let previous = Set(rows.compactMap { $0.column("item")?.string })
        let current = Set(keys.map { prefix + $0 })
        let added = current.subtracting(previous).subtracting(newer)
        let removed = previous.subtracting(current).subtracting(newer)
        try await saveChannelItems(Array(added), present: true, guild: guild)
        try await saveChannelItems(Array(removed), present: false, guild: guild)
        return removed
    }

    func dossierSummaries(for users: [UInt64], guild: UInt64) async throws
        -> [UInt64: (enlistedAt: Date, dayCount: Int, syncGeneration: UUID?)] {
        let (placeholders, bindings) = Self.userBatch(users, guild: guild)
        let rows = try await database.query("""
            SELECT p.user_id, p.enlisted, p.generation,
                (SELECT count(*) FROM dossier_days AS d WHERE d.guild_id = p.guild_id AND d.user_id = p.user_id) AS day_count
            FROM dossier_people AS p
            WHERE p.guild_id = $1 AND p.user_id IN (\(placeholders))
            """, bindings)
        return try Dictionary(uniqueKeysWithValues: rows.map { row in
            guard let token = row.column("generation")?.string, let dayCount = row.column("day_count")?.integer else {
                throw GuildStore.StoreError.invalidStoredValue
            }
            return (try row.id("user_id"), (try row.enlistedAt(), dayCount, DossierEnlistment.syncGeneration(in: token)))
        })
    }

    private struct DossierDayKey: Hashable {
        let user: UInt64
        let day: Int

        init(user: UInt64, day: Int) {
            self.user = user
            self.day = day
        }

        init(_ row: StoreRow) throws {
            guard let day = row.column("day")?.integer, day >= 0 else {
                throw GuildStore.StoreError.invalidStoredValue
            }
            self.init(user: try row.id("user_id"), day: day)
        }
    }

    private static let dossierReadPageBytes = 1024 * 1024

    /// Only candidates with equal enrollment times and day counts need exact comparison.
    /// Probe the expected day keys and their byte lengths before pulling stored JSON.
    func dossiersWithMatchingDays(_ candidates: [UInt64: DossierSnapshot], for guild: UInt64) async throws -> Set<UInt64> {
        var matching = Set(candidates.keys)
        let keys = candidates.sorted { $0.key < $1.key }.flatMap { user, person in
            person.days.keys.sorted().map { DossierDayKey(user: user, day: $0) }
        }
        for batch in Self.importBatches(keys) {
            try Task.checkCancellation()
            let expected = batch.filter { matching.contains($0.user) }
            guard !expected.isEmpty else { continue }
            let sizes = try await dossierDayRows(expected, for: guild, selecting: "octet_length(d.totals) AS byte_count")
            let measurements = try sizes.map { row in
                guard let size = row.column("byte_count")?.integer, size >= 0 else {
                    throw GuildStore.StoreError.invalidStoredValue
                }
                return (key: try DossierDayKey(row), size: size)
            }
            let missing = Set(expected).subtracting(measurements.map(\.key))
            matching.subtract(missing.map(\.user))
            var page = [DossierDayKey]()
            var remaining = Self.dossierReadPageBytes
            for (key, size) in measurements where matching.contains(key.user) {
                if !page.isEmpty, size > remaining {
                    matching.subtract(try await changedDossierDays(page, in: candidates, for: guild))
                    page.removeAll(keepingCapacity: true)
                    remaining = Self.dossierReadPageBytes
                }
                // One day larger than the budget is read on its own.
                if matching.contains(key.user) {
                    page.append(key)
                    remaining -= size
                }
            }
            matching.subtract(try await changedDossierDays(page, in: candidates, for: guild))
        }
        return matching
    }

    private func changedDossierDays(_ keys: [DossierDayKey], in candidates: [UInt64: DossierSnapshot],
                                    for guild: UInt64) async throws -> Set<UInt64> {
        guard !keys.isEmpty else { return [] }
        try Task.checkCancellation()
        let rows = try await dossierDayRows(keys, for: guild, selecting: "d.totals")
        guard rows.count == keys.count else { throw GuildStore.StoreError.invalidStoredValue }
        var changed = Set<UInt64>()
        for row in rows {
            let user = try row.id("user_id")
            let (day, totals) = try Self.dossierDay(row)
            if candidates[user]?.days[day] != totals { changed.insert(user) }
        }
        return changed
    }

    private func dossierDayRows(_ keys: [DossierDayKey], for guild: UInt64, selecting column: String) async throws -> [StoreRow] {
        var bindings: [StoreValue] = [.id(guild)]
        bindings.reserveCapacity(1 + keys.count * 2)
        let pairs = keys.map { key in
            let start = bindings.count + 1
            bindings += [.id(key.user), .integer(key.day)]
            return "($\(start), $\(start + 1))"
        }.joined(separator: ", ")
        // SQLite assigns numbered names like $1 by first appearance. Bind the guild first on both backends.
        return try await database.query("""
            SELECT d.user_id, d.day, \(column)
            FROM dossier_days AS d
            WHERE d.guild_id = $1 AND (d.user_id, d.day) IN (VALUES \(pairs))
            """, bindings)
    }

    /// The import transaction covers the cascading delete and every insert.
    func replaceDossierBatch(_ dossiers: [(user: UInt64, snapshot: DossierSnapshot, syncGeneration: UUID?)],
                             for guild: UInt64) async throws {
        guard !dossiers.isEmpty else { return }
        let (placeholders, bindings) = Self.userBatch(dossiers.map(\.user), guild: guild)
        _ = try await database.query("""
            DELETE FROM dossier_people WHERE guild_id = $1 AND user_id IN (\(placeholders))
            """, bindings)
        try await insertBatch(dossiers, into: "dossier_people (guild_id, user_id, enlisted, generation)",
                              sharing: [.id(guild)]) { user, snapshot, generation in
            // Replacing a dossier changes local consent even when the timestamp stays the same.
            let person = try DossierEnlistment.fresh(guild: guild, user: user, at: snapshot.enlistedAt,
                                                     syncGeneration: generation)
            return [.id(user), .float(person.enlistedAt.timeIntervalSince1970), .text(person.generation)]
        }
        try await insertDossierDays(dossiers.map { ($0.user, $0.snapshot.days) }, for: guild)
    }

    /// A newer local enlistment keeps its generation while the older channel event sets its activity.
    func replaceDossierDays(_ dossiers: [(user: UInt64, days: [Int: DossierTotals])], for guild: UInt64) async throws {
        for batch in Self.importBatches(dossiers) {
            let (placeholders, bindings) = Self.userBatch(batch.map(\.user), guild: guild)
            _ = try await database.query("""
                DELETE FROM dossier_days WHERE guild_id = $1 AND user_id IN (\(placeholders))
                """, bindings)
        }
        try await insertDossierDays(dossiers, for: guild)
    }

    private func insertDossierDays(_ dossiers: [(user: UInt64, days: [Int: DossierTotals])], for guild: UInt64) async throws {
        var days = [(user: UInt64, day: Int, totals: DossierTotals)]()
        for (user, recorded) in dossiers {
            for (day, totals) in recorded.sorted(by: { $0.key < $1.key }) {
                days.append((user, day, totals))
                if days.count == Self.importBatchSize {
                    try await insertDossierDayBatch(days, for: guild)
                    days.removeAll(keepingCapacity: true)
                }
            }
        }
        try await insertDossierDayBatch(days, for: guild)
    }

    private func insertDossierDayBatch(_ days: [(user: UInt64, day: Int, totals: DossierTotals)],
                                       for guild: UInt64) async throws {
        try await insertBatch(days, into: "dossier_days (guild_id, user_id, day, totals)",
                              sharing: [.id(guild)]) { user, day, totals in
            [.id(user)] + (try Self.dossierDayValues(day, totals))
        }
    }

    func days(guild: UInt64, user: UInt64, from: Int, through: Int) async throws -> [Int: DossierTotals] {
        let rows = try await database.query("""
            SELECT day,totals FROM dossier_days WHERE guild_id = $1 AND user_id = $2 AND day BETWEEN $3 AND $4
            """, [.id(guild), .id(user), .integer(from), .integer(through)])
        var result: [Int: DossierTotals] = [:]
        for row in rows {
            let (day, totals) = try Self.dossierDay(row)
            result[day] = totals
        }
        return result
    }

    func days(for users: [UInt64], guild: UInt64, from: Int, through: Int = .max) async throws -> [UInt64: [Int: DossierTotals]] {
        guard !users.isEmpty else { return [:] }
        let (placeholders, bindings) = Self.userBatch(users, guild: guild)
        let rows = try await database.query("""
            SELECT user_id, day, totals FROM dossier_days
            WHERE guild_id = $1 AND user_id IN (\(placeholders)) AND day BETWEEN $\(bindings.count + 1) AND $\(bindings.count + 2)
            """, bindings + [.integer(from), .integer(through)])
        var result = [UInt64: [Int: DossierTotals]]()
        for row in rows {
            let (day, totals) = try Self.dossierDay(row)
            result[try row.id("user_id"), default: [:]][day] = totals
        }
        return result
    }

    private static func dossierDay(_ row: StoreRow) throws -> (Int, DossierTotals) {
        guard let day = row.column("day")?.integer, day >= 0 else { throw GuildStore.StoreError.invalidStoredValue }
        let totals: DossierTotals = try row.decode("totals")
        try totals.validate()
        return (day, totals)
    }

    private static func dossierDayValues(_ day: Int, _ totals: DossierTotals) throws -> [StoreValue] {
        guard day >= 0 else { throw GuildStore.StoreError.invalidTimestamp }
        try totals.validate()
        return [.integer(day), try .json(totals)]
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
            """, [.id(guild), .id(user)] + (try Self.dossierDayValues(day, totals)))
    }

    func pruneDays(before oldest: Int) async throws {
        _ = try await database.query("DELETE FROM dossier_days WHERE day < $1", [.integer(oldest)])
    }

    func retireDossierCredits(guild: UInt64, user: UInt64) async throws {
        _ = try await database.query("""
            UPDATE sync_seen SET pending_item = NULL, displaced = 0 WHERE guild = $1 AND pending_item = $2
            """, [.id(guild), .text("dossier:\(user)")])
    }

    func retireDossierCredits(guild: UInt64, messages: [UInt64]) async throws {
        for batch in Self.importBatches(messages) {
            let (placeholders, bindings) = Self.userBatch(Array(batch), guild: guild)
            _ = try await database.query("""
                UPDATE sync_seen SET pending_item = NULL, displaced = 0
                WHERE guild = $1 AND kind = 'record' AND message IN (\(placeholders))
                """, bindings)
        }
    }

    func displaceLocalCredits(guild: UInt64, item: String) async throws {
        _ = try await database.query("UPDATE sync_seen SET displaced = 1 WHERE guild = $1 AND pending_item = $2",
                                     [.id(guild), .text(item)])
    }

    func pruneSyncSources(now: Date) async throws {
        _ = try await database.query("DELETE FROM sync_seen WHERE seen_at < $1",
                                     [.float(now.timeIntervalSince1970 - 14 * 86_400)])
    }

    /// An authoritative snapshot can omit an entire server's worth of scores or dossiers.
    /// Only read IDs and keep the deletes within the same binding budget as activity imports.
    func deleteOmittedActivity(for guild: UInt64, now: Date, keepingDossier: @Sendable (UInt64) -> Bool,
                               keepingScore: @Sendable (UInt64) -> Bool) async throws {
        for table in ["dossier_people", "raads_scores"] {
            let dossier = table == "dossier_people"
            let columns = dossier ? "user_id, generation" : "user_id"
            let rows = try await database.query("SELECT \(columns) FROM \(table) WHERE guild_id = $1", [.id(guild)])
            var omitted = [UInt64]()
            for row in rows {
                let id = try row.id("user_id")
                if dossier ? keepingDossier(id) : keepingScore(id) { continue }
                if dossier { try await withdrawDossierGeneration(row, guild: guild, user: id, now: now) }
                omitted.append(id)
            }
            for batch in Self.importBatches(omitted) {
                let (placeholders, bindings) = Self.userBatch(Array(batch), guild: guild)
                _ = try await database.query("""
                    DELETE FROM \(table) WHERE guild_id = $1 AND user_id IN (\(placeholders))
                    """, bindings)
            }
        }
    }

    func raadsScore(for guild: UInt64, user: UInt64) async throws -> Int? {
        let rows = try await database.query("SELECT score FROM raads_scores WHERE guild_id = $1 AND user_id = $2",
                                            [.id(guild), .id(user)])
        return try rows.first.map(Self.score)
    }

    func saveRaadsScore(_ score: Int, for guild: UInt64, user: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO raads_scores (guild_id, user_id, score) VALUES ($1, $2, $3)
            \(Self.raadsScoreConflict)
            """, [.id(guild)] + (try Self.raadsScoreValues(score, user: user)))
    }

    func raadsScores(for users: [UInt64], guild: UInt64) async throws -> [UInt64: Int] {
        var scores = [UInt64: Int]()
        for batch in Self.importBatches(users) {
            try Task.checkCancellation()
            let (placeholders, bindings) = Self.userBatch(Array(batch), guild: guild)
            let rows = try await database.query("""
                SELECT user_id, score FROM raads_scores WHERE guild_id = $1 AND user_id IN (\(placeholders))
                """, bindings)
            for row in rows { scores[try row.id("user_id")] = try Self.score(row) }
        }
        return scores
    }

    func saveRaadsScoreBatch(_ scores: [(key: UInt64, value: Int)], for guild: UInt64) async throws {
        try await insertBatch(scores, into: "raads_scores (guild_id, user_id, score)", sharing: [.id(guild)],
                              onConflict: Self.raadsScoreConflict) { user, score in
            try Self.raadsScoreValues(score, user: user)
        }
    }

    private static let raadsScoreConflict = "ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score"

    private static func raadsScoreValues(_ score: Int, user: UInt64) throws -> [StoreValue] {
        guard user > 0, RaadsCommands.scores.contains(score) else { throw GuildStore.StoreError.invalidStoredValue }
        return [.id(user), .integer(score)]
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

extension StoreValue {
    static func id(_ value: UInt64) -> StoreValue { .text(String(value)) }

    fileprivate static func json(_ value: some Encodable) throws -> StoreValue {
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
