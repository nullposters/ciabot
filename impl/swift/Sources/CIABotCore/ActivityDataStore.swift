import Foundation
import SQLiteNIO

package struct ActivityImportResult: Sendable {
    package var changes = [String]()
    package var skipped = [String]()
    package var ignored = [String]()
    package var changed: Bool { !changes.isEmpty }
}

extension GuildStore {
    package func activityData(for guild: UInt64, includeDossiers: Bool, now: Date) async throws -> ActivityDataFile {
        try await activitySnapshot(for: guild, includeDossiers: includeDossiers, now: now).data
    }

    /// Capture definitions, counts, scores and optional dossiers in one SQLite read transaction.
    /// Encoding the two files afterwards cannot see a concurrent edit or tally deletion.
    func activitySnapshot(for guild: UInt64, includeDossiers: Bool, now: Date) async throws
        -> (settings: GuildSettings, tallies: TallyDefinitions, data: ActivityDataFile) {
        try await transaction(writing: false) {
            try await storedActivity(for: guild, includeDossiers: includeDossiers, now: now)
        }
    }

    func storedActivity(for guild: UInt64, includeDossiers: Bool, now: Date) async throws
        -> (settings: GuildSettings, tallies: TallyDefinitions, data: ActivityDataFile) {
        let settings = try await requireSettings(for: guild)
        let tallies = try await storedTallies(for: guild)
        var document = ActivityDataFile()
        document.pause = .cleared
        if settings.pausedForever { document.pause = .forever }
        else if let until = settings.pausedUntil, now < until { document.pause = .until(until) }
        document.tallies = [:]
        for tally in tallies.all {
            document.tallies?[tally.name] = try await countMap(tally.name, guild: guild)
        }
        document.raads = try await storedRaadsScores(for: guild)
        if includeDossiers {
            let today = try Self.day(at: now)
            let rows = try await database.query("SELECT user_id,enlisted FROM dossier_people WHERE guild_id = ?", [.text(String(guild))])
            var people = [UInt64: DossierSnapshot]()
            for row in rows {
                guard case .text(let raw) = row.column("user_id"), let user = UInt64(raw), user > 0, String(user) == raw,
                      let enlisted = row.column("enlisted")?.double, enlisted.isFinite, enlisted >= 0 else {
                    throw StoreError.invalidStoredValue
                }
                let recorded = try await days(guild: guild, user: user, from: today - 89, through: today)
                people[user] = .init(enlistedAt: Date(timeIntervalSince1970: enlisted), days: recorded)
            }
            document.dossiers = people
        }
        return (settings, tallies, document)
    }

    package func importActivity(_ file: ActivityDataFile, for guild: UInt64, now: Date, apply: Bool) async throws -> ActivityImportResult {
        try await transaction(writing: apply) {
            try await applyActivity(file, for: guild, now: now, apply: apply, local: true)
        }
    }

    /// Caller owns the transaction. Only a confirmed local import may enqueue changes.
    @discardableResult
    func applyActivity(_ file: ActivityDataFile, for guild: UInt64, now: Date, apply: Bool, local: Bool) async throws -> ActivityImportResult {
        var settings = try await requireSettings(for: guild)
        var result = ActivityImportResult(ignored: file.ignored)
        if let pause = file.pause {
            if apply && local { stage(.pause, guild: guild) }
            let until: Date?
            let forever: Bool
            switch pause {
            case .cleared: until = nil; forever = false
            case .forever: until = nil; forever = true
            case .until(let time): until = time; forever = false
            }
            if until != settings.pausedUntil || forever != settings.pausedForever {
                settings.pausedUntil = until
                settings.pausedForever = forever
                if apply { try await saveSettings(settings, for: guild) }
                switch pause {
                case .cleared: result.changes.append("Clear the pause.")
                case .forever: result.changes.append("Pause until resumed.")
                case .until(let date): result.changes.append("Set the pause deadline to Unix time \(date.timeIntervalSince1970).")
                }
            }
        }
        if let tallies = file.tallies {
            let known = Set(try await storedTallies(for: guild).all.map(\.name))
            for (name, counts) in tallies.sorted(by: { $0.key < $1.key }) {
                guard known.contains(name) else { result.skipped.append(name); continue }
                let before = try await countMap(name, guild: guild)
                guard counts != before else { continue }
                if apply {
                    try await replaceCounts(counts, name: name, guild: guild)
                    if local { stage(.counts(name), guild: guild) }
                }
                if counts.isEmpty {
                    result.changes.append("Clear all \(before.count) stored counts for tally \(name).")
                } else {
                    result.changes.append("Replace the counts for tally \(name) (\(before.count) stored, \(counts.count) in the file).")
                }
            }
        }
        if let files = file.dossiers {
            let today = try Self.day(at: now)
            for (user, person) in files.sorted(by: { $0.key < $1.key }) {
                if apply && local { stage(.dossier(user, includeDays: true), guild: guild) }
                let retained = person.days.filter { $0.key >= today - 89 }
                let previous = try await storedPerson(guild: guild, user: user)
                let previousDays = try await days(guild: guild, user: user, from: Int.min, through: Int.max)
                guard previous?.enlistedAt != person.enlistedAt || previousDays != retained else { continue }
                if apply {
                    // A replacement is a new consent generation, even when the file repeats the timestamp.
                    try await deletePerson(guild: guild, user: user)
                    try await insertPerson(guild: guild, user: user, at: person.enlistedAt)
                    for (day, totals) in retained { try await saveDay(guild: guild, user: user, day: day, totals: totals) }
                }
                result.changes.append("Replace the dossier for user \(user) (\(previousDays.count) stored days) with the supplied enlistment and \(retained.count) days.")
            }
        }
        if let scores = file.raads, !scores.isEmpty {
            if apply && local {
                for user in scores.keys.sorted() { stage(.raads(user), guild: guild) }
            }
            let previous = try await storedRaadsScores(for: guild)
            let changed = scores.filter { previous[$0.key] != $0.value }
            if !changed.isEmpty {
                let replaced = changed.keys.count { previous[$0] != nil }
                if apply {
                    for (user, score) in changed.sorted(by: { $0.key < $1.key }) {
                        try await saveRaadsScore(score, for: guild, user: user)
                    }
                }
                result.changes.append("RAADS-R scores: \(changed.count) to import, including \(replaced) replacements.")
            }
        }
        return result
    }

    func countMap(_ name: String, guild: UInt64) async throws -> [UInt64: TallyCount] {
        let rows = try await rankedCounts(name, for: guild)
        var counts = [UInt64: TallyCount]()
        for (userID, count) in rows {
            guard count.lastCountedAt.timeIntervalSince1970 >= 0,
                  counts.updateValue(count, forKey: userID) == nil else { throw StoreError.invalidStoredValue }
        }
        return counts
    }

    func replaceCounts(_ counts: [UInt64: TallyCount], name: String, guild: UInt64) async throws {
        let key: [SQLiteData] = [.text(String(guild)), .text(name)]
        _ = try await database.query("DELETE FROM tally_counts WHERE guild_id = ? AND tally_name = ?", key)
        for (user, count) in counts {
            _ = try await database.query("""
                INSERT INTO tally_counts (guild_id,tally_name,author_id,total,last_counted_at) VALUES (?,?,?,?,?)
                """, key + [.text(String(user)), .text(String(count.total)), .float(count.lastCountedAt.timeIntervalSinceReferenceDate)])
        }
    }
}
