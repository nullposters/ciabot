import Foundation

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

    /// Capture definitions, counts, scores and optional dossiers in one read transaction.
    /// Encoding the two files afterwards cannot see a concurrent edit or tally deletion.
    func activitySnapshot(for guild: UInt64, includeDossiers: Bool, now: Date) async throws
        -> (settings: GuildSettings, tallies: TallyDefinitions, data: ActivityDataFile) {
        try await transaction(writing: false) {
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
                var people = [UInt64: DossierSnapshot]()
                for (user, enlistedAt) in try await session.people(for: guild) {
                    let recorded = try await days(guild: guild, user: user, from: today - 89, through: today)
                    people[user] = .init(enlistedAt: enlistedAt, days: recorded)
                }
                document.dossiers = people
            }
            return (settings, tallies, document)
        }
    }

    package func importActivity(_ file: ActivityDataFile, for guild: UInt64, now: Date, apply: Bool) async throws -> ActivityImportResult {
        try await transaction(writing: apply) {
            var settings = try await requireSettings(for: guild)
            var result = ActivityImportResult(ignored: file.ignored)
            if let pause = file.pause {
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
                    if apply { try await replaceCounts(counts, name: name, guild: guild) }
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
    }

    private func countMap(_ name: String, guild: UInt64) async throws -> [UInt64: TallyCount] {
        let rows = try await session.rankedCounts(name, for: guild)
        var counts = [UInt64: TallyCount]()
        for (userID, count) in rows {
            guard count.lastCountedAt.timeIntervalSince1970 >= 0,
                  counts.updateValue(count, forKey: userID) == nil else { throw StoreError.invalidStoredValue }
        }
        return counts
    }

    private func replaceCounts(_ counts: [UInt64: TallyCount], name: String, guild: UInt64) async throws {
        try await session.resetTally(name, for: guild)
        for (user, count) in counts {
            let key = TallyCount.Key(guildID: guild, tallyName: name, originalAuthorID: user)
            try await session.saveCount(count, for: key)
        }
    }
}
