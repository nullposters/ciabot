import Foundation
import SQLiteNIO

extension SyncEnvelope {
    /// Resolve inventory outside SQLite, once per post. Invalid TOML will be skipped at its own index.
    package var requestedChannels: Set<UInt64>? {
        var channels = Set<UInt64>()
        var needed = false
        for event in events {
            switch event {
            case .settings(let text), .state(let text, _):
                if let file = try? SettingsImport(Data(text.utf8)) {
                    needed = true
                    channels.formUnion(file.requestedChannels)
                }
            default: break
            }
        }
        return needed ? channels : nil
    }
}

private struct SyncVersion: Comparable {
    let id: UInt64
    let position: Int

    static func < (lhs: Self, rhs: Self) -> Bool {
        (lhs.id, lhs.position) < (rhs.id, rhs.position)
    }
}

private enum InvalidSyncEvent: Error { case invalid }

extension DossierTotals {
    /// Add the same one-message delta whether it came from this gateway or another bot.
    mutating func add(_ delta: DossierTotals) throws {
        func sum(_ current: Int, _ amount: Int) throws -> Int {
            let (value, overflow) = current.addingReportingOverflow(amount)
            guard !overflow, value >= 0 else { throw GuildStore.StoreError.invalidStoredValue }
            return value
        }
        guard hours.count == 24, delta.hours.count == 24 else { throw GuildStore.StoreError.invalidStoredValue }
        messages = try sum(messages, delta.messages)
        redactions = try sum(redactions, delta.redactions)
        scored = try sum(scored, delta.scored)
        for i in hours.indices { hours[i] = try sum(hours[i], delta.hours[i]) }
        for (key, n) in delta.interests.counts { interests.counts[key] = try sum(interests.counts[key] ?? 0, n) }
        for (key, n) in delta.channels { channels[key] = try sum(channels[key] ?? 0, n) }
        for (key, n) in delta.replies { replies[key] = try sum(replies[key] ?? 0, n) }
    }
}

extension GuildStore {
    /// Store snowflakes as decimal text. Order versions numerically in Swift, never via SQLite REAL.
    func createSyncTables() async throws {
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
                PRIMARY KEY (guild, kind, message)
            )
            """)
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
    }

    func pruneSyncSources(now: Date) async throws {
        _ = try await database.query("DELETE FROM sync_seen WHERE seen_at < ?", [
            .float(now.timeIntervalSince1970 - 14 * 86_400)
        ])
    }

    private func remember(guild: UInt64, kind: String, message: UInt64, now: Date, pending: String? = nil) async throws -> Bool {
        let rows = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at,pending_item) VALUES (?,?,?,?,?)
            ON CONFLICT DO NOTHING RETURNING message
            """, [.text(String(guild)), .text(kind), .text(String(message)), .float(now.timeIntervalSince1970),
                  pending.map(SQLiteData.text) ?? .null])
        return !rows.isEmpty
    }

    @discardableResult
    func rememberSyncSource(guild: UInt64, tally: String?, message: UInt64, pending: String? = nil) async throws -> Bool {
        let now = syncSession?.now() ?? Date()
        if pending != nil && !fresh(message, now: now) { return false }
        return try await remember(guild: guild, kind: tally.map { "count:" + $0 } ?? "record",
                                  message: message, now: now, pending: pending)
    }

    // A local credit is visible immediately, before its place in the channel order is known.
    // If a replacement erases it first, the first occurrence in history must add it back.
    // Keep this distinction through a lost HTTP response and a restart.
    private func displaceLocalCredits(guild: UInt64, item: String) async throws {
        _ = try await database.query("UPDATE sync_seen SET displaced = 1 WHERE guild = ? AND pending_item = ?",
                                     [.text(String(guild)), .text(item)])
    }

    private func needsCredit(guild: UInt64, tally: String?, message: UInt64, now: Date) async throws -> Bool {
        let key: [SQLiteData] = [.text(String(guild)), .text(tally.map { "count:" + $0 } ?? "record"), .text(String(message))]
        let rows = try await database.query("""
            SELECT pending_item, displaced FROM sync_seen WHERE guild = ? AND kind = ? AND message = ?
            """, key)
        guard let row = rows.first else { return true }
        guard case .text = row.column("pending_item") else { return false }
        if case .integer(1) = row.column("displaced") { return true }
        try await finishCredit(guild: guild, tally: tally, message: message, now: now)
        return false
    }

    private func finishCredit(guild: UInt64, tally: String?, message: UInt64, now: Date) async throws {
        _ = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at) VALUES (?,?,?,?)
            ON CONFLICT (guild,kind,message) DO UPDATE SET pending_item = NULL, displaced = 0
            """, [.text(String(guild)), .text(tally.map { "count:" + $0 } ?? "record"), .text(String(message)),
                  .float(now.timeIntervalSince1970)])
    }

    package func syncCursor(guild: UInt64, channel: UInt64) async throws -> UInt64? {
        try await transaction(writing: false) { try await storedCursor(guild, channel) }
    }

    private func storedCursor(_ guild: UInt64, _ channel: UInt64) async throws -> UInt64? {
        let rows = try await database.query("SELECT message FROM sync_cursor WHERE guild = ? AND channel = ?",
                                            [.text(String(guild)), .text(String(channel))])
        guard let row = rows.first else { return nil }
        guard let id = row.column("message")?.string.flatMap(UInt64.init) else { throw StoreError.invalidStoredValue }
        return id
    }

    @discardableResult
    package func startSync(guild: UInt64, channel: UInt64, startingAfter: UInt64,
                           now: @escaping @Sendable () -> Date = Date.init) async throws -> UInt64 {
        // Publish the session before releasing the connection to the next local writer.
        try await transaction(afterCommit: {
            if syncSession?.guild != guild || syncSession?.channel != channel {
                syncSession = SyncSession(guild: guild, channel: channel, now: now)
            }
        }) {
            _ = try await requireSettings(for: guild)
            if let current = try await storedCursor(guild, channel) { return current }
            try await advanceCursor(guild, channel, startingAfter)
            return startingAfter
        }
    }

    package func stopSync() async {
        await acquireConnection()
        syncSession = nil
        releaseConnection()
    }

    private func advanceCursor(_ guild: UInt64, _ channel: UInt64, _ message: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO sync_cursor (guild,channel,message) VALUES (?,?,?)
            ON CONFLICT (guild,channel) DO UPDATE SET message = excluded.message
            WHERE (length(excluded.message), excluded.message) > (length(sync_cursor.message), sync_cursor.message)
            """, [.text(String(guild)), .text(String(channel)), .text(String(message))])
    }

    package func advanceSyncCursor(guild: UInt64, channel: UInt64, message: UInt64) async throws {
        try await transaction {
            guard syncSession?.guild == guild, syncSession?.channel == channel else { throw StoreError.unknownGuild(guild) }
            try await advanceCursor(guild, channel, message)
        }
    }

    private func newer(_ version: SyncVersion, than key: String, guild: UInt64) async throws -> Bool {
        let rows = try await database.query("""
            SELECT message, position FROM sync_versions WHERE guild = ? AND item IN ('state', ?)
            """, [.text(String(guild)), .text(key)])
        return try rows.allSatisfy { row in
            guard let message = row.column("message")?.string.flatMap(UInt64.init),
                  case .integer(let position) = row.column("position") else { throw StoreError.invalidStoredValue }
            return version > SyncVersion(id: message, position: Int(position))
        }
    }

    private func saveVersion(_ version: SyncVersion, key: String, guild: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO sync_versions (guild,item,message,position) VALUES (?,?,?,?)
            ON CONFLICT (guild,item) DO UPDATE SET message = excluded.message, position = excluded.position
            """, [.text(String(guild)), .text(key), .text(String(version.id)), .integer(SQLiteInt64(version.position))])
    }

    /// The caller supplies ordered history. An older unseen post can still contain a new delta.
    /// Only schema errors are local to an event. A failed write rolls back even the seen marker.
    @discardableResult
    package func applySync(_ envelope: SyncEnvelope, guild: UInt64, channel: UInt64, message: UInt64,
                           now: Date, inventory: GuildInventory? = nil, isSelf: Bool = false) async throws -> [Int] {
        try await transaction {
            guard syncSession?.guild == guild, syncSession?.channel == channel else { throw StoreError.unknownGuild(guild) }
            guard try await remember(guild: guild, kind: "post", message: message, now: now) else { return [] }
            var invalid = [Int]()
            let pending = isSelf ? syncSession?.pendingKeys ?? [] : []
            for (index, event) in envelope.events.enumerated() {
                do {
                    try await applyEvent(event, guild: guild, version: .init(id: message, position: index),
                                         now: now, inventory: inventory, pending: pending)
                } catch is InvalidSyncEvent {
                    invalid.append(index)
                } catch is TransferError {
                    invalid.append(index)
                }
            }
            try await advanceCursor(guild, channel, message)
            return invalid
        }
    }

    private func applyEvent(_ event: SyncEvent, guild: UInt64, version: SyncVersion, now: Date,
                            inventory: GuildInventory?, pending: Set<String>) async throws {
        let key: String
        switch event {
        case .invalid: throw InvalidSyncEvent.invalid
        case .unknown: return
        case let .count(tally, user, message, at):
            try await addPeerCount(guild: guild, name: tally, user: user, message: message, at: at, now: now)
            return
        case let .record(user, message, day, totals):
            let today = try Self.day(at: now)
            guard day >= today - 89, day <= today, fresh(message, now: now),
                  try await storedPerson(guild: guild, user: user) != nil,
                  try await needsCredit(guild: guild, tally: nil, message: message, now: now) else { return }
            var sum = try await days(guild: guild, user: user, from: day, through: day)[day] ?? .init()
            do { try sum.add(totals) } catch { throw InvalidSyncEvent.invalid }
            try await saveDay(guild: guild, user: user, day: day, totals: sum)
            try await finishCredit(guild: guild, tally: nil, message: message, now: now)
            return
        case .settings: key = "settings"
        case .pause: key = "pause"
        case let .counts(name, _): key = "counts:" + name
        case let .dossier(user, _, _): key = "dossier:\(user)"
        case let .raads(user, _): key = "raads:\(user)"
        case .state: key = "state"
        }
        guard try await newer(version, than: key, guild: guild) else { return }
        // The snapshot can take time to reach Discord. Edits queued after it was serialized
        // must survive the sender reading its own earlier replacement.
        if !pending.contains(key) {
            switch event {
            case let .settings(text):
                try await applySettings(text, guild: guild, inventory: inventory)
            case let .pause(pause):
                var file = ActivityDataFile()
                file.pause = pause
                try await applyActivity(file, for: guild, now: now, apply: true, local: false)
            case let .counts(name, counts):
                try await checkTally(name, guild: guild)
                try await replaceCounts(counts, name: name, guild: guild)
                try await displaceLocalCredits(guild: guild, item: key)
            case let .dossier(user, enlisted, days):
                if days != nil || enlisted == nil { try await displaceLocalCredits(guild: guild, item: key) }
                if let enlisted {
                    if let days {
                        var file = ActivityDataFile()
                        file.dossiers = [user: .init(enlistedAt: enlisted, days: days)]
                        try await applyActivity(file, for: guild, now: now, apply: true, local: false)
                    } else {
                        try await insertPerson(guild: guild, user: user, at: enlisted)
                        _ = try await database.query("""
                            UPDATE dossier_people SET enlisted = ?, generation = hex(randomblob(16))
                            WHERE guild_id = ? AND user_id = ? AND enlisted != ?
                            """, [.float(enlisted.timeIntervalSince1970), .text(String(guild)), .text(String(user)),
                                  .float(enlisted.timeIntervalSince1970)])
                    }
                } else { try await deletePerson(guild: guild, user: user) }
            case let .raads(user, score):
                if let score { try await saveRaadsScore(score, for: guild, user: user) }
                else { try await deleteRaadsScore(for: guild, user: user) }
            case let .state(text, file):
                try await applyState(text, data: file, guild: guild, version: version, now: now,
                                     inventory: inventory, pending: pending)
            default: break
            }
        }
        try await saveVersion(version, key: key, guild: guild)
    }

    private func fresh(_ message: UInt64, now: Date) -> Bool {
        SyncRoleProtocol.timestamp(of: message) >= now.addingTimeInterval(-14 * 86_400)
    }

    private func checkTally(_ name: String, guild: UInt64) async throws {
        do { _ = try await requireTally(name, for: guild) }
        catch StoreError.unknownTally { throw InvalidSyncEvent.invalid }
    }

    private func addPeerCount(guild: UInt64, name: String, user: UInt64, message: UInt64, at: Date, now: Date) async throws {
        try await checkTally(name, guild: guild)
        guard fresh(message, now: now),
              try await needsCredit(guild: guild, tally: name, message: message, now: now) else { return }
        let key: [SQLiteData] = [.text(String(guild)), .text(name), .text(String(user))]
        let rows = try await database.query("""
            SELECT total,last_counted_at FROM tally_counts WHERE guild_id = ? AND tally_name = ? AND author_id = ?
            """, key)
        let previous = try rows.first.map(Self.count(from:))
        let total = previous?.total ?? 0
        guard total < .max else { throw InvalidSyncEvent.invalid }
        try await saveCount(.init(total: total + 1, lastCountedAt: max(at, previous?.lastCountedAt ?? at)), key: key)
        try await finishCredit(guild: guild, tally: name, message: message, now: now)
    }

    private func applySettings(_ text: String, guild: UInt64, inventory: GuildInventory?, write: Bool = true) async throws {
        let file = try SettingsImport(Data(text.utf8))
        let previous = try await requireSettings(for: guild)
        let oldTallies = try await storedTallies(for: guild)
        var settings = previous
        // Unlike a selective settings import, absence of the list deletes all tallies.
        var tallies = try TallyDefinitions([])
        _ = try file.project(guild: guild, inventory: inventory, settings: &settings, tallies: &tallies)
        if write {
            try await saveConfiguration(settings, tallies, previous: previous, oldTallies: oldTallies, guildID: guild)
        }
    }

    private func applyState(_ text: String, data: ActivityDataFile, guild: UInt64, version: SyncVersion,
                            now: Date, inventory: GuildInventory?, pending: Set<String>) async throws {
        // A late snapshot must preserve individual replacements we have already seen from its future.
        let rows = try await database.query("""
            SELECT item FROM sync_versions WHERE guild = ? AND
                (length(message),message,position) > (?,?,?)
            """, [.text(String(guild)), .integer(SQLiteInt64(String(version.id).count)),
                  .text(String(version.id)), .integer(SQLiteInt64(version.position))])
        let keep = pending.union(rows.compactMap { $0.column("item")?.string })
        try await applySettings(text, guild: guild, inventory: inventory, write: !keep.contains("settings"))
        let local = try await database.query("""
            SELECT DISTINCT pending_item FROM sync_seen WHERE guild = ? AND pending_item IS NOT NULL
            """, [.text(String(guild))])
        for row in local {
            if let key = row.column("pending_item")?.string, !keep.contains(key) {
                try await displaceLocalCredits(guild: guild, item: key)
            }
        }
        var replacement = data
        if keep.contains("pause") { replacement.pause = nil }
        for tally in try await storedTallies(for: guild).all {
            if keep.contains("counts:" + tally.name) { replacement.tallies?[tally.name] = nil }
            else if replacement.tallies?[tally.name] == nil {
                try await replaceCounts([:], name: tally.name, guild: guild)
            }
        }
        // Track absence, too. A newer deletion must not be resurrected by this snapshot.
        for user in data.dossiers?.keys ?? [:].keys where keep.contains("dossier:\(user)") {
            replacement.dossiers?[user] = nil
        }
        for user in data.raads?.keys ?? [:].keys where keep.contains("raads:\(user)") {
            replacement.raads?[user] = nil
        }
        for (table, prefix) in [("dossier_people", "dossier"), ("raads_scores", "raads")] {
            let users = try await database.query("SELECT user_id FROM \(table) WHERE guild_id = ?", [.text(String(guild))])
            for row in users {
                guard let user = row.column("user_id")?.string.flatMap(UInt64.init) else { throw StoreError.invalidStoredValue }
                guard !keep.contains("\(prefix):\(user)") else { continue }
                if prefix == "dossier", data.dossiers?[user] == nil { try await deletePerson(guild: guild, user: user) }
                if prefix == "raads", data.raads?[user] == nil { try await deleteRaadsScore(for: guild, user: user) }
            }
        }
        try await applyActivity(replacement, for: guild, now: now, apply: true, local: false)
    }
}
