import Foundation
import SQLiteNIO

/// Swift String equality folds canonical equivalents. Interest names are identified
/// by their exact Unicode scalar sequences, including across SQLite round trips.
package struct InterestCounts: Codable, Equatable, Sendable, ExpressibleByDictionaryLiteral {
    var counts: [Data: Int] = [:]

    init(_ entries: [String: Int]) {
        for (name, count) in entries { self[name] = count }
    }

    package init(dictionaryLiteral entries: (String, Int)...) {
        for (name, count) in entries { self[name] = count }
    }

    package subscript(_ name: String) -> Int? {
        get { counts[Data(name.utf8)] }
        set { counts[Data(name.utf8)] = newValue }
    }

    private struct Entry: Codable {
        let name: String
        let count: Int
    }

    package init(from decoder: Decoder) throws {
        let container = try decoder.singleValueContainer()
        // Older rows stored a JSON object. Use name/value pairs for new rows so
        // decoding a dictionary can't merge two different names.
        if let legacy = try? container.decode([String: Int].self) {
            self.init(legacy)
        } else {
            self.init([:])
            for entry in try container.decode([Entry].self) {
                guard self[entry.name] == nil else { throw GuildStore.StoreError.invalidStoredValue }
                self[entry.name] = entry.count
            }
        }
    }

    package func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(counts.map { Entry(name: String(decoding: $0.key, as: UTF8.self), count: $0.value) })
    }
}

package struct DossierTotals: Codable, Equatable, Sendable {
    package var messages, scored, redactions: Int
    package var hours: [Int]
    package var interests: InterestCounts
    package var channels, replies: [String: Int]

    package init(messages: Int = 0, scored: Int = 0, redactions: Int = 0,
                 hours: [Int] = Array(repeating: 0, count: 24),
                 interests: [String: Int] = [:], channels: [String: Int] = [:], replies: [String: Int] = [:]) {
        self.messages = messages
        self.scored = scored
        self.redactions = redactions
        self.hours = hours
        self.interests = InterestCounts(interests)
        self.channels = channels
        self.replies = replies
    }

    func validate() throws {
        guard messages >= 0, scored >= 0, redactions >= 0, hours.count == 24, hours.allSatisfy({ $0 >= 0 }),
              interests.counts.values.allSatisfy({ $0 > 0 }) else { throw GuildStore.StoreError.invalidStoredValue }
        for map in [channels, replies] {
            for (key, value) in map {
                guard value > 0, let id = UInt64(key), id > 0, String(id) == key else {
                    throw GuildStore.StoreError.invalidStoredValue
                }
            }
        }
    }
}

package struct DossierSnapshot: Equatable, Sendable {
    package let enlistedAt: Date
    package let days: [Int: DossierTotals]
}

package struct DossierEnlistment: Equatable, Sendable {
    let guild: UInt64
    let user: UInt64
    let generation: String
    package let enlistedAt: Date
}

/// The consent and channel policy needed once a queued original's thread resolves.
package struct DossierIntake: Sendable {
    let enlistment: DossierEnlistment
    let channelMode: ChannelMode
    let channels: [UInt64]
    let dossierChannels: [UInt64]
}

extension GuildStore {
    func createDossierTables() async throws {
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

    static func day(at now: Date) throws -> Int {
        let value = floor(now.timeIntervalSince1970 / 86_400)
        guard let day = Int(exactly: value), day >= Int.min + 89 else { throw StoreError.invalidTimestamp }
        return day
    }

    package func enlistedCount(for guild: UInt64) async throws -> Int {
        try await transaction(writing: false) {
            let rows = try await database.query("SELECT count(*) AS n FROM dossier_people WHERE guild_id = ?", [.text(String(guild))])
            guard let n = rows.first?.column("n")?.integer else { throw StoreError.invalidStoredValue }
            return Int(n)
        }
    }

    @discardableResult
    package func enlist(for guild: UInt64, user: UInt64, at now: Date, eligible: @Sendable (GuildSettings) -> Bool) async throws -> Bool {
        try await transaction {
            let settings = try await requireSettings(for: guild)
            guard settings.dossiersEnabled && eligible(settings) else { return false }
            let added = try await insertPerson(guild: guild, user: user, at: now)
            if added { stage(.dossier(user, includeDays: false), guild: guild) }
            return added
        }
    }

    @discardableResult
    func insertPerson(guild: UInt64, user: UInt64, at now: Date) async throws -> Bool {
        guard now.timeIntervalSince1970.isFinite, now.timeIntervalSince1970 >= 0, user != 0 else { throw StoreError.invalidStoredValue }
        let rows = try await database.query("""
            INSERT INTO dossier_people (guild_id,user_id,enlisted,generation) VALUES (?,?,?,?)
            ON CONFLICT (guild_id,user_id) DO NOTHING RETURNING user_id
            """, [.text(String(guild)), .text(String(user)), .float(now.timeIntervalSince1970), .text(UUID().uuidString)])
        return !rows.isEmpty
    }

    @discardableResult
    package func forget(for guild: UInt64, user: UInt64) async throws -> Bool {
        try await transaction {
            let deleted = try await deletePerson(guild: guild, user: user)
            if deleted { stage(.dossier(user, includeDays: false), guild: guild) }
            return deleted
        }
    }

    @discardableResult
    func deletePerson(guild: UInt64, user: UInt64) async throws -> Bool {
        let rows = try await database.query("DELETE FROM dossier_people WHERE guild_id = ? AND user_id = ? RETURNING user_id",
                                            [.text(String(guild)), .text(String(user))])
        return !rows.isEmpty
    }

    package func enlistment(for guild: UInt64, user: UInt64) async throws -> DossierEnlistment? {
        try await transaction(writing: false) { try await storedPerson(guild: guild, user: user) }
    }

    /// Reserve this snapshot at gateway intake, before later commands can re-enable recording.
    package func queueDossierIntake(guild: UInt64, user: UInt64, roles: Set<UInt64>?,
                                    timestamp: Date, content: String) -> Task<DossierIntake?, Error> {
        queueRead { store in
            guard let consent = try await store.storedPerson(guild: guild, user: user),
                  timestamp >= consent.enlistedAt else { return nil }
            let settings = try await store.requireSettings(for: guild)
            guard settings.dossiersEnabled, !MessageEligibility.bypasses(content, prefix: settings.bypassPrefix) else { return nil }
            for entry in settings.exclusions where entry.features.contains(.dossiers) {
                switch entry.target {
                case .user(user): return nil
                // A later member lookup can't establish which roles the author had at receipt.
                case .role(let id) where roles?.contains(id) != false: return nil
                default: break
                }
            }
            return DossierIntake(enlistment: consent,
                                 channelMode: settings.channelsCover == .everything ? settings.channelMode : .all,
                                 channels: settings.channels, dossierChannels: settings.dossierChannels)
        }
    }

    func storedPerson(guild: UInt64, user: UInt64) async throws -> DossierEnlistment? {
        let rows = try await database.query("SELECT enlisted,generation FROM dossier_people WHERE guild_id = ? AND user_id = ?",
                                            [.text(String(guild)), .text(String(user))])
        guard let row = rows.first else { return nil }
        guard let time = row.column("enlisted")?.double, time.isFinite, time >= 0, let generation = row.column("generation")?.string
        else { throw StoreError.invalidStoredValue }
        return .init(guild: guild, user: user, generation: generation, enlistedAt: Date(timeIntervalSince1970: time))
    }

    func days(guild: UInt64, user: UInt64, from: Int, through: Int) async throws -> [Int: DossierTotals] {
        let rows = try await database.query("""
            SELECT day,totals FROM dossier_days WHERE guild_id = ? AND user_id = ? AND day BETWEEN ? AND ?
            """, [.text(String(guild)), .text(String(user)), .integer(SQLiteInt64(from)), .integer(SQLiteInt64(through))])
        var result = [Int: DossierTotals]()
        for row in rows {
            guard case .integer(let day) = row.column("day"), day >= 0 else { throw StoreError.invalidStoredValue }
            let totals = try Self.decode(DossierTotals.self, from: row, column: "totals")
            try totals.validate()
            result[Int(day)] = totals
        }
        return result
    }

    package func dossier(for guild: UInt64, user: UInt64, now: Date) async throws -> DossierSnapshot? {
        try await transaction(writing: false) {
            guard let person = try await storedPerson(guild: guild, user: user) else { return nil }
            let today = try Self.day(at: now)
            return try await .init(enlistedAt: person.enlistedAt, days: days(guild: guild, user: user, from: today-89, through: today))
        }
    }

    package func topTally(for guild: UInt64, user: UInt64) async throws -> (name: String, count: UInt64)? {
        try await transaction(writing: false) {
            let rows = try await database.query("""
                SELECT tally_name,total FROM tally_counts WHERE guild_id = ? AND author_id = ?
                ORDER BY length(total) DESC, total DESC, tally_name LIMIT 1
                """, [.text(String(guild)), .text(String(user))])
            guard let row = rows.first else { return nil }
            guard let name = row.column("tally_name")?.string, let count = row.column("total")?.string.flatMap(UInt64.init)
            else { throw StoreError.invalidStoredValue }
            return (name, count)
        }
    }

    func saveDay(guild: UInt64, user: UInt64, day: Int, totals: DossierTotals) async throws {
        guard day >= 0 else { throw StoreError.invalidTimestamp }
        try totals.validate()
        _ = try await database.query("""
            INSERT INTO dossier_days (guild_id,user_id,day,totals) VALUES (?,?,?,?)
            ON CONFLICT (guild_id,user_id,day) DO UPDATE SET totals = excluded.totals
            """, [.text(String(guild)), .text(String(user)), .integer(SQLiteInt64(day)), try Self.json(totals)])
    }

    @discardableResult
    package func recordDossier(_ token: DossierEnlistment, at timestamp: Date, channel: UInt64, replyAuthor: UInt64?,
                               redacted: Bool, scored: Bool, interest: String?, messageID: UInt64? = nil,
                               eligible: @Sendable (GuildSettings) -> Bool) async throws -> Bool {
        try await transaction {
            let settings = try await requireSettings(for: token.guild)
            guard settings.dossiersEnabled, eligible(settings),
                  try await storedPerson(guild: token.guild, user: token.user) == token else { return false }
            let day = try Self.day(at: timestamp)
            let seconds = timestamp.timeIntervalSince1970.truncatingRemainder(dividingBy: 86_400)
            let hour = Int((seconds < 0 ? seconds + 86_400 : seconds) / 3600)
            guard channel != 0 else { throw StoreError.invalidStoredValue }
            var delta = DossierTotals(messages: 1, scored: scored ? 1 : 0, redactions: redacted ? 1 : 0)
            delta.hours[hour] = 1
            delta.channels[String(channel)] = 1
            if let replyAuthor, replyAuthor != token.user && replyAuthor != 0 {
                delta.replies[String(replyAuthor)] = 1
            }
            if scored, let interest { delta.interests[interest] = 1 }
            if let messageID, syncSession?.guild == token.guild {
                guard try await rememberSyncSource(guild: token.guild, tally: nil, message: messageID,
                                                   pending: "dossier:\(token.user)") else { return false }
                stage(.delta(.record(user: token.user, message: messageID, day: day, totals: delta)), guild: token.guild)
            }
            var totals = try await days(guild: token.guild, user: token.user, from: day, through: day)[day] ?? .init()
            try totals.add(delta)
            try await saveDay(guild: token.guild, user: token.user, day: day, totals: totals)
            return true
        }
    }

    package func pruneDossiers(now: Date) async throws {
        try await transaction {
            try await pruneSyncSources(now: now)
            let oldest = try Self.day(at: now) - 89
            _ = try await database.query("DELETE FROM dossier_days WHERE day < ?", [.integer(SQLiteInt64(oldest))])
        }
    }

    package func runDossierPruning(now: @Sendable () -> Date = Date.init,
                                   sleep: @Sendable () async throws -> Void = { try await Task.sleep(for: .seconds(86_400)) },
                                   onError: @Sendable (any Error) -> Void) async {
        while !Task.isCancelled {
            do { try await pruneDossiers(now: now()) }
            catch { onError(error) }
            do { try await sleep() }
            catch { return }
        }
    }
}
