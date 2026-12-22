import Foundation

extension SyncEnvelope {
    /// Share lookups across events. The store checks each result after validating the settings it belongs to.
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

package struct SyncInventory: Sendable {
    package enum Failure: Error { case refused, unavailable }

    let current: GuildInventory?
    private let guildFailure: Failure?
    private let channelFailures: [UInt64: Failure]

    package init(_ current: GuildInventory?, guildFailure: Failure? = nil, channelFailures: [UInt64: Failure] = [:]) {
        self.current = current
        self.guildFailure = guildFailure
        self.channelFailures = channelFailures
    }

    func verify(_ file: SettingsImport) throws {
        if let guildFailure { throw guildFailure }
        guard !channelFailures.isEmpty else { return }
        let failures = file.requestedChannels.compactMap { channelFailures[$0] }
        // A refused event can be skipped even if another of its lookups could be retried.
        if failures.contains(.refused) { throw Failure.refused }
        if let failure = failures.first { throw failure }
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

private extension StoreSession {
    func remember(guild: UInt64, kind: String, message: UInt64, now: Date, pending: String? = nil) async throws -> Bool {
        let rows = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at,pending_item) VALUES ($1,$2,$3,$4,NULLIF($5,''))
            ON CONFLICT DO NOTHING RETURNING message
            """, [.id(guild), .text(kind), .id(message), .float(now.timeIntervalSince1970), .text(pending ?? "")])
        return !rows.isEmpty
    }

    // A local credit is visible immediately, before its place in the channel order is known.
    // If a replacement erases it first, the first occurrence in history must add it back.
    // Keep this distinction through a lost HTTP response and a restart.
    func needsCredit(guild: UInt64, tally: String?, message: UInt64, now: Date) async throws -> Bool {
        let rows = try await database.query("""
            SELECT pending_item, displaced FROM sync_seen WHERE guild = $1 AND kind = $2 AND message = $3
            """, [.id(guild), .text(tally.map { "count:" + $0 } ?? "record"), .id(message)])
        guard let row = rows.first else { return true }
        guard case .text = row.column("pending_item") else { return false }
        if case .integer(1) = row.column("displaced") { return true }
        try await finishCredit(guild: guild, tally: tally, message: message, now: now)
        return false
    }

    func finishCredit(guild: UInt64, tally: String?, message: UInt64, now: Date) async throws {
        _ = try await database.query("""
            INSERT INTO sync_seen (guild,kind,message,seen_at) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild,kind,message) DO UPDATE SET pending_item = NULL, displaced = 0
            """, [.id(guild), .text(tally.map { "count:" + $0 } ?? "record"), .id(message),
                  .float(now.timeIntervalSince1970)])
    }

    func storedCursor(_ guild: UInt64, _ channel: UInt64) async throws -> UInt64? {
        let rows = try await database.query("SELECT message FROM sync_cursor WHERE guild = $1 AND channel = $2",
                                            [.id(guild), .id(channel)])
        guard let row = rows.first else { return nil }
        guard let id = row.column("message")?.string.flatMap(UInt64.init) else { throw GuildStore.StoreError.invalidStoredValue }
        return id
    }

    func advanceCursor(_ guild: UInt64, _ channel: UInt64, _ message: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO sync_cursor (guild,channel,message) VALUES ($1,$2,$3)
            ON CONFLICT (guild,channel) DO UPDATE SET message = excluded.message
            WHERE (length(excluded.message), excluded.message) > (length(sync_cursor.message), sync_cursor.message)
            """, [.id(guild), .id(channel), .id(message)])
    }

    func newer(_ version: SyncVersion, than key: String, guild: UInt64) async throws -> Bool {
        let rows = try await database.query("""
            SELECT message, position FROM sync_versions WHERE guild = $1 AND item IN ('state', $2)
            """, [.id(guild), .text(key)])
        return try rows.allSatisfy { row in
            guard let message = row.column("message")?.string.flatMap(UInt64.init),
                  let position = row.column("position")?.integer else { throw GuildStore.StoreError.invalidStoredValue }
            return version > SyncVersion(id: message, position: position)
        }
    }

    func saveVersion(_ version: SyncVersion, key: String, guild: UInt64) async throws {
        _ = try await database.query("""
            INSERT INTO sync_versions (guild,item,message,position) VALUES ($1,$2,$3,$4)
            ON CONFLICT (guild,item) DO UPDATE SET message = excluded.message, position = excluded.position
            """, [.id(guild), .text(key), .id(version.id), .integer(version.position)])
    }

    func newerKeys(than version: SyncVersion, guild: UInt64) async throws -> Set<String> {
        let rows = try await database.query("""
            SELECT item FROM sync_versions WHERE guild = $1 AND
                (length(message),message,position) > ($2,$3,$4)
            """, [.id(guild), .integer(String(version.id).count), .id(version.id), .integer(version.position)])
        return Set(rows.compactMap { $0.column("item")?.string })
    }

    func displaceLocalCredits(guild: UInt64, keeping keys: Set<String>) async throws {
        if keys.isEmpty {
            _ = try await database.query("UPDATE sync_seen SET displaced = 1 WHERE guild = $1 AND pending_item IS NOT NULL",
                                         [.id(guild)])
            return
        }
        let local = try await database.query("""
            SELECT DISTINCT pending_item FROM sync_seen WHERE guild = $1 AND pending_item IS NOT NULL
            """, [.id(guild)])
        for row in local {
            if let key = row.column("pending_item")?.string, !keys.contains(key) {
                try await displaceLocalCredits(guild: guild, item: key)
            }
        }
    }
}

extension GuildStore {
    @discardableResult
    func rememberSyncSource(guild: UInt64, tally: String?, message: UInt64, pending: String? = nil) async throws -> Bool {
        let now = syncSession?.now() ?? Date()
        if pending != nil && !fresh(message, now: now) { return false }
        return try await session.remember(guild: guild, kind: tally.map { "count:" + $0 } ?? "record",
                                          message: message, now: now, pending: pending)
    }

    package func syncCursor(guild: UInt64, channel: UInt64) async throws -> UInt64? {
        try await transaction(writing: false) { try await session.storedCursor(guild, channel) }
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
            if let current = try await session.storedCursor(guild, channel) { return current }
            try await session.advanceCursor(guild, channel, startingAfter)
            return startingAfter
        }
    }

    package func stopSync() async {
        await acquireConnection()
        syncSession = nil
        releaseConnection()
    }

    package func advanceSyncCursor(guild: UInt64, channel: UInt64, message: UInt64) async throws {
        try await transaction {
            guard syncSession?.guild == guild, syncSession?.channel == channel else { throw StoreError.unknownGuild(guild) }
            try await session.advanceCursor(guild, channel, message)
        }
    }

    /// The caller supplies ordered history. An older unseen post can still contain a new delta.
    /// A failed write or unresolved inventory rolls back even the seen marker.
    @discardableResult
    package func applySync(_ envelope: SyncEnvelope, guild: UInt64, channel: UInt64, message: UInt64,
                           now: Date, inventory: GuildInventory? = nil, isSelf: Bool = false) async throws -> [Int] {
        try await applySync(envelope, guild: guild, channel: channel, message: message, now: now,
                            inventory: SyncInventory(inventory), isSelf: isSelf)
    }

    @discardableResult
    package func applySync(_ envelope: SyncEnvelope, guild: UInt64, channel: UInt64, message: UInt64,
                           now: Date, inventory: SyncInventory, isSelf: Bool = false) async throws -> [Int] {
        try await transaction {
            guard let syncSession, syncSession.guild == guild, syncSession.channel == channel else {
                throw StoreError.unknownGuild(guild)
            }
            guard try await session.remember(guild: guild, kind: "post", message: message, now: now) else { return [] }
            var invalid = [Int]()
            // Only a newer local replacement supersedes our own post. Apply its base even
            // with queued deltas, which regain displaced credit once they reach history.
            let pending = isSelf ? Set(syncSession.replacements.keys) : []
            for (index, event) in envelope.events.enumerated() {
                do {
                    try await applyEvent(event, guild: guild, version: .init(id: message, position: index),
                                         now: now, inventory: inventory, pending: pending)
                } catch is InvalidSyncEvent {
                    invalid.append(index)
                } catch is TransferError {
                    invalid.append(index)
                } catch SyncInventory.Failure.refused {
                    invalid.append(index)
                }
            }
            try await session.advanceCursor(guild, channel, message)
            return invalid
        }
    }

    private func applyEvent(_ event: SyncEvent, guild: UInt64, version: SyncVersion, now: Date,
                            inventory: SyncInventory, pending: Set<String>) async throws {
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
                  try await session.needsCredit(guild: guild, tally: nil, message: message, now: now) else { return }
            var sum = try await days(guild: guild, user: user, from: day, through: day)[day] ?? .init()
            do { try sum.add(totals) } catch { throw InvalidSyncEvent.invalid }
            try await session.saveDay(guild: guild, user: user, day: day, totals: sum)
            try await session.finishCredit(guild: guild, tally: nil, message: message, now: now)
            return
        case .settings: key = "settings"
        case .pause: key = "pause"
        case let .counts(name, _): key = "counts:" + name
        case let .dossier(user, _, _): key = "dossier:\(user)"
        case let .raads(user, _): key = "raads:\(user)"
        case .state: key = "state"
        }
        guard try await session.newer(version, than: key, guild: guild) else { return }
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
                try await session.replaceCounts(counts, for: name, guild: guild)
                try await session.displaceLocalCredits(guild: guild, item: key)
            case let .dossier(user, enlisted, days):
                if days != nil || enlisted == nil { try await session.displaceLocalCredits(guild: guild, item: key) }
                if let enlisted {
                    if let days {
                        var file = ActivityDataFile()
                        file.dossiers = [user: .init(enlistedAt: enlisted, days: days)]
                        try await applyActivity(file, for: guild, now: now, apply: true, local: false)
                    } else {
                        try await session.syncEnlistment(.fresh(guild: guild, user: user, at: enlisted))
                    }
                } else { try await deletePerson(guild: guild, user: user) }
            case let .raads(user, score):
                if let score { try await session.saveRaadsScore(score, for: guild, user: user) }
                else { _ = try await session.deleteRaadsScore(for: guild, user: user) }
            case let .state(text, file):
                try await applyState(text, data: file, guild: guild, version: version, now: now,
                                     inventory: inventory, pending: pending)
            default: break
            }
        }
        try await session.saveVersion(version, key: key, guild: guild)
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
              try await session.needsCredit(guild: guild, tally: name, message: message, now: now) else { return }
        let key = TallyCount.Key(guildID: guild, tallyName: name, originalAuthorID: user)
        let previous = try await session.count(for: key)
        let total = previous?.total ?? 0
        guard total < .max else { throw InvalidSyncEvent.invalid }
        try await session.saveCount(.init(total: total + 1, lastCountedAt: max(at, previous?.lastCountedAt ?? at)), for: key)
        try await session.finishCredit(guild: guild, tally: name, message: message, now: now)
    }

    private func applySettings(_ text: String, guild: UInt64, inventory: SyncInventory, write: Bool = true) async throws {
        let file = try SettingsImport(Data(text.utf8))
        let previous = try await requireSettings(for: guild)
        let oldTallies = try await storedTallies(for: guild)
        var settings = previous
        // Unlike a selective settings import, absence of the list deletes all tallies.
        var tallies = try TallyDefinitions([])
        _ = try file.project(guild: guild, inventory: inventory.current, settings: &settings, tallies: &tallies)
        try inventory.verify(file)
        if write {
            try await saveConfiguration(settings, tallies, previous: previous, oldTallies: oldTallies,
                                        guildID: guild, local: false)
        }
    }

    private func applyState(_ text: String, data: ActivityDataFile, guild: UInt64, version: SyncVersion,
                            now: Date, inventory: SyncInventory, pending: Set<String>) async throws {
        // A late snapshot must preserve individual replacements we have already seen from its future.
        let keep = try await pending.union(session.newerKeys(than: version, guild: guild))
        try await applySettings(text, guild: guild, inventory: inventory, write: !keep.contains("settings"))
        try await session.displaceLocalCredits(guild: guild, keeping: keep)
        var replacement = data
        if keep.contains("pause") { replacement.pause = nil }
        for tally in try await storedTallies(for: guild).all {
            if keep.contains("counts:" + tally.name) { replacement.tallies?[tally.name] = nil }
            else if replacement.tallies?[tally.name] == nil {
                try await session.resetTally(tally.name, for: guild)
            }
        }
        // Track absence, too. A newer deletion must not be resurrected by this snapshot.
        for user in data.dossiers?.keys ?? [:].keys where keep.contains("dossier:\(user)") {
            replacement.dossiers?[user] = nil
        }
        for user in data.raads?.keys ?? [:].keys where keep.contains("raads:\(user)") {
            replacement.raads?[user] = nil
        }
        try await session.deleteOmittedActivity(
            for: guild, keepingDossier: { data.dossiers?[$0] != nil || keep.contains("dossier:\($0)") },
            keepingScore: { data.raads?[$0] != nil || keep.contains("raads:\($0)") }
        )
        try await applyActivity(replacement, for: guild, now: now, apply: true, local: false)
    }
}
