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
            var people = [UInt64: DossierSnapshot]()
            let enlisted = try await session.people(for: guild)
            for batch in StoreSession.importBatches(enlisted) {
                try Task.checkCancellation()
                let recorded = try await session.days(for: batch.map(\.user), guild: guild, from: today - 89, through: today)
                for (user, enlistedAt) in batch {
                    people[user] = .init(enlistedAt: enlistedAt, days: recorded[user] ?? [:])
                }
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

    /// The caller owns the transaction. Only a confirmed local import goes back out to peers.
    @discardableResult
    func applyActivity(_ file: ActivityDataFile, for guild: UInt64, now: Date, apply: Bool, local: Bool,
                       preserveDossierEnlistments: Bool = false) async throws -> ActivityImportResult {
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
                    try await session.replaceCounts(counts, for: name, guild: guild)
                    if local {
                        try await session.clearPendingTallyCooldowns(name, guild: guild)
                        stage(.counts(name), guild: guild)
                    }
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
            result.changes += try await importDossiers(files, for: guild, oldestDay: today - 89, apply: apply,
                                                       preserveEnlistments: preserveDossierEnlistments)
        }
        if let scores = file.raads, let change = try await importScores(scores, for: guild, apply: apply) {
            result.changes.append(change)
        }
        if apply && local && syncSession?.guild == guild {
            for user in file.dossiers?.keys ?? [:].keys { stage(.dossier(user, includeDays: true), guild: guild) }
            for user in file.raads?.keys ?? [:].keys { stage(.raads(user), guild: guild) }
        }
        return result
    }

    private func importDossiers(_ dossiers: [UInt64: DossierSnapshot], for guild: UInt64, oldestDay: Int,
                                apply: Bool, preserveEnlistments: Bool) async throws -> [String] {
        var changes = [String]()
        for batch in StoreSession.importBatches(dossiers.sorted { $0.key < $1.key }) {
            let stored = try await session.dossierSummaries(for: batch.map(\.key), guild: guild)
            let incoming = batch.map { user, person in
                let days = person.days.filter { $0.key >= oldestDay }
                return (user: user, snapshot: DossierSnapshot(enlistedAt: person.enlistedAt, days: days))
            }
            let candidates = incoming.filter { user, person in
                stored[user]?.enlistedAt == person.enlistedAt && stored[user]?.dayCount == person.days.count
            }
            let unchanged = try await session.dossiersWithMatchingDays(Dictionary(uniqueKeysWithValues: candidates), for: guild)
            var replacedPeople = [(user: UInt64, snapshot: DossierSnapshot, syncGeneration: UUID?)]()
            var replacedDays = [(user: UInt64, days: [Int: DossierTotals])]()
            for (user, person) in incoming where !unchanged.contains(user) {
                let previousDayCount = stored[user]?.dayCount ?? 0
                changes.append("Replace the dossier for user \(user) (\(previousDayCount) stored days) with the supplied enlistment and \(person.days.count) days.")
                // Messages from this enlistment may still be processing when our snapshot arrives.
                if preserveEnlistments && stored[user]?.enlistedAt == person.enlistedAt {
                    replacedDays.append((user, person.days))
                } else {
                    replacedPeople.append((user, person, stored[user]?.syncGeneration))
                }
            }
            if apply {
                try await session.replaceDossierBatch(replacedPeople, for: guild)
                try await session.replaceDossierDays(replacedDays, for: guild)
            }
        }
        return changes
    }

    private func importScores(_ scores: [UInt64: Int], for guild: UInt64, apply: Bool) async throws -> String? {
        var changed = 0
        var replaced = 0
        for batch in StoreSession.importBatches(scores.sorted { $0.key < $1.key }) {
            let previous = try await session.raadsScores(for: batch.map(\.key), guild: guild)
            let updates = batch.filter { previous[$0.key] != $0.value }
            changed += updates.count
            replaced += updates.count { previous[$0.key] != nil }
            if apply { try await session.saveRaadsScoreBatch(updates, for: guild) }
        }
        guard changed > 0 else { return nil }
        return "RAADS-R scores: \(changed) to import, including \(replaced) replacements."
    }

    func countMap(_ name: String, guild: UInt64) async throws -> [UInt64: TallyCount] {
        let rows = try await session.rankedCounts(name, for: guild)
        var counts = [UInt64: TallyCount]()
        for (userID, count) in rows {
            guard count.lastCountedAt.timeIntervalSince1970 >= 0,
                  counts.updateValue(count, forKey: userID) == nil else { throw StoreError.invalidStoredValue }
        }
        return counts
    }
}
