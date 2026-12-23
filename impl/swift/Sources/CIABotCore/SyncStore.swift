import Foundation

extension SyncEnvelope {
    /// Share lookups across events whose settings pass preflight.
    package func requestedChannels(guild: UInt64) -> Set<UInt64>? {
        var channels = Set<UInt64>()
        var needed = false
        for event in events {
            switch event {
            case .settings(let text), .state(let text, _):
                guard let file = try? SettingsImport(Data(text.utf8)),
                      let requested = file.syncRequestedChannels(guild: guild) else { continue }
                needed = true
                channels.formUnion(requested)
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

    func sawDossierGeneration(guild: UInt64, message: UInt64, generation: UUID) async throws -> Bool {
        try await !database.query("SELECT 1 FROM sync_seen WHERE guild = $1 AND kind = $2 AND message = $3",
                                  [.id(guild), .text("record:" + generation.uuidString), .id(message)]).isEmpty
    }

    func withdrewDossierGeneration(guild: UInt64, user: UInt64, generation: UUID) async throws -> Bool {
        try await !database.query("SELECT 1 FROM sync_seen WHERE guild = $1 AND kind = $2 AND message = $3",
                                  [.id(guild), .text("withdrawn-dossier:" + generation.uuidString), .id(user)]).isEmpty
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
            ON CONFLICT (guild,kind,message) DO UPDATE SET
                pending_item = NULL, displaced = 0, pending_count_author = NULL, pending_count_at = NULL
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

    func rememberPendingTallyCredit(_ key: TallyCount.Key, message: UInt64, at: Date) async throws -> Bool {
        let now = syncSession?.now() ?? Date()
        guard fresh(message, now: now) else { return false }
        return try await session.rememberPendingTallyCredit(key, message: message, at: at, now: now)
    }

    func rememberDossierGeneration(guild: UInt64, message: UInt64, generation: UUID) async throws {
        let now = syncSession?.now() ?? Date()
        _ = try await session.remember(guild: guild, kind: "record:" + generation.uuidString, message: message, now: now)
    }

    package func syncCursor(guild: UInt64, channel: UInt64) async throws -> UInt64? {
        try await transaction(writing: false) { try await session.storedCursor(guild, channel) }
    }

    /// Capture writes after validation even when Discord cannot supply the first cursor yet.
    package func beginSyncCapture(guild: UInt64, channel: UInt64, now: @escaping @Sendable () -> Date) async {
        await acquireConnection()
        defer { releaseConnection() }
        ensureSyncSession(guild: guild, channel: channel, now: now)
    }

    private func ensureSyncSession(guild: UInt64, channel: UInt64, now: @escaping @Sendable () -> Date) {
        guard syncSession?.guild != guild || syncSession?.channel != channel else { return }
        syncSession = SyncSession(guild: guild, channel: channel, now: now)
    }

    @discardableResult
    package func startSync(guild: UInt64, channel: UInt64, startingAfter: UInt64,
                           now: @escaping @Sendable () -> Date = Date.init) async throws -> UInt64 {
        // Publish the session before releasing the connection to the next local writer.
        try await transaction(afterCommit: {
            ensureSyncSession(guild: guild, channel: channel, now: now)
        }) {
            _ = try await requireSettings(for: guild)
            if let current = try await session.storedCursor(guild, channel) { return current }
            // A new channel starts at its head with this bot's existing files as its baseline.
            _ = try await session.database.query("DELETE FROM sync_channel_items WHERE guild_id = $1", [.id(guild)])
            _ = try await session.database.query("""
                INSERT INTO sync_channel_items (guild_id,item)
                SELECT guild_id, 'dossier:' || user_id FROM dossier_people WHERE guild_id = $1
                UNION ALL
                SELECT guild_id, 'counts:' || name FROM tallies WHERE guild_id = $1
                """, [.id(guild)])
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

    /// Resolve a lost commit reply before another transaction or upload uses the queue.
    /// The caller holds the store reservation throughout the check and queue update.
    func reconcileSyncWithdrawal() async throws {
        guard let current = syncSession, let withdrawal = current.pendingWithdrawal else { return }
        // The PostgreSQL writer lock waits for the original transaction to finish on the server.
        try await session.database.begin(writing: true)
        do {
            // The post marker and retirement of the unsent sources commit together.
            let rows = try await session.database.query("""
                SELECT 1 FROM sync_seen WHERE guild = $1 AND kind = 'post' AND message = $2
                """, [.id(current.guild), .id(withdrawal.post)])
            try Task.checkCancellation()
            try await session.database.commit()
            if !rows.isEmpty { syncSession?.discardRecords(for: withdrawal.users) }
            syncSession?.pendingWithdrawal = nil
        } catch {
            try? await session.database.rollback()
            throw error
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
        var forgotten = Set<UInt64>()
        return try await transaction(afterCommit: {
            syncSession?.discardRecords(for: forgotten)
        }, afterUncertainCommit: {
            if !forgotten.isEmpty { syncSession?.pendingWithdrawal = (message, forgotten) }
        }) {
            guard let syncSession, syncSession.guild == guild, syncSession.channel == channel else {
                throw StoreError.unknownGuild(guild)
            }
            guard try await session.remember(guild: guild, kind: "post", message: message, now: now) else { return [] }
            var invalid = [Int]()
            // The live store already includes local replacements that appear later in history.
            // Deltas alone never protect a base: displaced ones regain credit at their occurrence.
            let pending = syncSession.pendingReplacementKeys(after: message)
            let pendingResets = syncSession.pendingResetKeys(after: message)
            for (index, event) in envelope.events.enumerated() {
                do {
                    // A paired self deletion precedes the new consent already in the live store.
                    // On restart, clear earlier days but keep the new token and its queued records.
                    var protected = pending
                    if isSelf, case .dossier(let user, nil, _) = event,
                       index + 1 < envelope.events.count,
                       case .dossier(user, .some, _) = envelope.events[index + 1] {
                        let key = "dossier:\(user)"
                        if syncSession.sentResets[key] == message { continue }
                        protected.insert(key)
                    }
                    let generation: UUID?
                    switch event {
                    case .dossier(let user, .some, nil) where index > 0:
                        // Only a declaration following its own deletion establishes a shared generation.
                        if case .dossier(user, nil, nil) = envelope.events[index - 1] {
                            generation = envelope.dossierGenerations[index]
                        } else { generation = nil }
                    case .record: generation = envelope.dossierGenerations[index]
                    default: generation = nil
                    }
                    try await applyEvent(event, generation: generation, guild: guild,
                                         version: .init(id: message, position: index), now: now, inventory: inventory,
                                         pending: protected, pendingResets: pendingResets, isSelf: isSelf, forgotten: &forgotten)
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

    private func applyEvent(_ event: SyncEvent, generation: UUID?, guild: UInt64, version: SyncVersion, now: Date,
                            inventory: SyncInventory, pending: Set<String>, pendingResets: Set<String>,
                            isSelf: Bool, forgotten: inout Set<UInt64>) async throws {
        let key: String
        switch event {
        case .invalid: throw InvalidSyncEvent.invalid
        case .unknown: return
        case let .count(tally, user, message, at):
            try await addPeerCount(guild: guild, name: tally, user: user, message: message, at: at, now: now,
                                   masked: pendingResets.contains("counts:" + tally))
            return
        case let .record(user, message, day, totals):
            let today = try Self.day(at: now)
            guard day >= today - 89, day <= today, fresh(message, now: now),
                  try await session.channelHas("dossier:\(user)", guild: guild) else { return }
            let person = try await storedPerson(guild: guild, user: user)
            let activeGeneration = person?.syncGeneration
            if let generation, generation != activeGeneration {
                // A replica that started after the declaration can apply this as an ordinary record.
                guard activeGeneration == nil,
                      try await !session.withdrewDossierGeneration(guild: guild, user: user, generation: generation) else { return }
            }
            if pendingResets.contains("dossier:\(user)") || person == nil {
                if let generation, generation == activeGeneration {
                    try await rememberDossierGeneration(guild: guild, message: message, generation: generation)
                }
                try await session.finishCredit(guild: guild, tally: nil, message: message, now: now)
                return
            }
            if try await !session.needsCredit(guild: guild, tally: nil, message: message, now: now) {
                // A credit known only under an older consent does not cover this tagged record.
                guard let generation, generation == activeGeneration,
                      try await !session.sawDossierGeneration(guild: guild, message: message, generation: generation) else { return }
            }
            var sum = try await days(guild: guild, user: user, from: day, through: day)[day] ?? .init()
            do { try sum.add(totals) } catch { throw InvalidSyncEvent.invalid }
            try await session.saveDay(guild: guild, user: user, day: day, totals: sum)
            if let activeGeneration {
                try await rememberDossierGeneration(guild: guild, message: message, generation: activeGeneration)
            }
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
        if case let .counts(name, _) = event {
            try await checkChannelTally(name, guild: guild)
        }
        if case let .settings(text) = event {
            _ = try await applySettings(text, guild: guild, inventory: inventory, write: !pending.contains(key),
                                        keepingCounts: pendingResets)
        } else if case let .dossier(user, enlisted, days) = event {
            try await applyDossier(user, enlisted: enlisted, days: days, generation: generation, guild: guild, now: now,
                                   keepEnlistment: pending.contains(key), keepDays: pendingResets.contains(key),
                                   isSelf: isSelf, forgotten: &forgotten)
        } else if !pending.contains(key) {
            switch event {
            case let .pause(pause):
                var file = ActivityDataFile()
                file.pause = pause
                try await applyActivity(file, for: guild, now: now, apply: true, local: false)
            case let .counts(name, counts) where !pendingResets.contains(key):
                if try await session.tally(name, for: guild) != nil {
                    try await session.replaceCounts(counts, for: name, guild: guild)
                } else {
                    try await session.replaceDeferredTallyCounts(counts, for: name, guild: guild)
                }
                try await session.displaceLocalCredits(guild: guild, item: key)
            case let .raads(user, score):
                if let score { try await session.saveRaadsScore(score, for: guild, user: user) }
                else { _ = try await session.deleteRaadsScore(for: guild, user: user) }
            case let .state(text, file):
                try await applyState(text, data: file, guild: guild, version: version, now: now,
                                     inventory: inventory, pending: pending, pendingResets: pendingResets,
                                     isSelf: isSelf, forgotten: &forgotten)
            default: break
            }
        }
        try await session.saveVersion(version, key: key, guild: guild)
    }

    /// Finalize unsent sources before a later event in this envelope can replay them.
    /// For prepared batches, wait until the sender establishes whether Discord accepted them.
    private func retireQueuedRecords(guild: UInt64, forgotten: inout Set<UInt64>,
                                     matching deleted: (UInt64) -> Bool) async throws {
        guard let syncSession else { return }
        var messages = syncSession.deltas.compactMap { change -> UInt64? in
            guard case let .delta(.record(user, message, _, _), _) = change, deleted(user) else { return nil }
            forgotten.insert(user)
            return message
        }
        for batch in syncSession.prepared {
            for (user, message) in batch.records where deleted(user) {
                forgotten.insert(user)
                if !batch.submitted { messages.append(message) }
            }
        }
        try await session.retireDossierCredits(guild: guild, messages: messages)
    }

    private func applyDossier(_ user: UInt64, enlisted: Date?, days: [Int: DossierTotals]?, generation: UUID?,
                              guild: UInt64, now: Date, keepEnlistment: Bool, keepDays: Bool, isSelf: Bool,
                              forgotten: inout Set<UInt64>) async throws {
        if !keepDays {
            if keepEnlistment {
                if (days != nil || enlisted == nil), try await storedPerson(guild: guild, user: user) != nil {
                    let oldest = try Self.day(at: now) - 89
                    let replacement = days?.filter { $0.key >= oldest } ?? [:]
                    try await session.replaceDossierDays([(user, replacement)], for: guild)
                    try await session.displaceLocalCredits(guild: guild, item: "dossier:\(user)")
                }
            } else {
                if days != nil || enlisted == nil {
                    try await session.displaceLocalCredits(guild: guild, item: "dossier:\(user)")
                }
                if let enlisted, let days {
                    let file = ActivityDataFile(dossiers: [user: .init(enlistedAt: enlisted, days: days)])
                    try await applyActivity(file, for: guild, now: now, apply: true, local: false,
                                            preserveDossierEnlistments: isSelf)
                } else if let enlisted {
                    let previous = try await storedPerson(guild: guild, user: user)
                    try await session.syncEnlistment(.fresh(guild: guild, user: user, at: enlisted,
                                                            syncGeneration: generation ?? previous?.syncGeneration))
                } else {
                    try await deletePerson(guild: guild, user: user, now: now)
                    try await retireQueuedRecords(guild: guild, forgotten: &forgotten) { $0 == user }
                }
            }
        }
        // Local commands can change consent before the corresponding declaration reaches history.
        try await session.saveChannelItems(["dossier:\(user)"], present: enlisted != nil, guild: guild)
    }

    private func fresh(_ message: UInt64, now: Date) -> Bool {
        SyncRoleProtocol.timestamp(of: message) >= now.addingTimeInterval(-14 * 86_400)
    }

    private func checkChannelTally(_ name: String, guild: UInt64) async throws {
        guard try await session.channelHas("counts:" + name, guild: guild) else { throw InvalidSyncEvent.invalid }
    }

    private func addPeerCount(guild: UInt64, name: String, user: UInt64, message: UInt64, at: Date, now: Date,
                              masked: Bool) async throws {
        try await checkChannelTally(name, guild: guild)
        guard fresh(message, now: now) else { return }
        guard !masked else {
            try await session.finishCredit(guild: guild, tally: name, message: message, now: now)
            return
        }
        let key = TallyCount.Key(guildID: guild, tallyName: name, originalAuthorID: user)
        guard try await session.needsCredit(guild: guild, tally: name, message: message, now: now) else { return }
        // The definition may be declared in history while a local settings write hides it.
        let deferred = try await session.tally(name, for: guild) == nil
        let previous = if deferred {
            try await session.deferredTallyCount(for: key)
        } else {
            try await session.count(for: key)
        }
        let total = previous?.total ?? 0
        guard total < .max else { throw InvalidSyncEvent.invalid }
        let count = TallyCount(total: total + 1, lastCountedAt: max(at, previous?.lastCountedAt ?? at))
        if deferred { try await session.saveDeferredTallyCount(count, for: key) }
        else { try await session.saveCount(count, for: key) }
        try await session.finishCredit(guild: guild, tally: name, message: message, now: now)
    }

    private func applySettings(_ text: String, guild: UInt64, inventory: SyncInventory, write: Bool,
                               keepingCounts: Set<String>, newerSettings: Bool = false) async throws -> Set<String> {
        let file = try SettingsImport(Data(text.utf8))
        let previous = try await requireSettings(for: guild)
        let oldTallies = try await storedTallies(for: guild)
        var settings = previous
        // Sync carries an export. Python elides the default random mode and dossier values.
        let defaults = GuildSettings.defaults
        settings.randomMode = defaults.randomMode
        settings.dossiersEnabled = defaults.dossiersEnabled
        settings.dossierInterests = defaults.dossierInterests
        settings.dossierExamples = defaults.dossierExamples
        settings.dossierReactions = defaults.dossierReactions
        settings.dossierChannels = defaults.dossierChannels
        // Unlike a selective settings import, absence of the list deletes all tallies.
        var tallies = try TallyDefinitions([])
        _ = try file.project(guild: guild, inventory: inventory.current, settings: &settings, tallies: &tallies)
        try inventory.verify(file)
        let names = Set(tallies.all.map(\.name))
        if !newerSettings {
            try await session.replaceChannelItems("counts:", keys: names, guild: guild)
        }
        if write {
            try await saveConfiguration(settings, tallies, previous: previous, oldTallies: oldTallies,
                                        guildID: guild, local: false)
        } else {
            // The newer settings can restore a definition deleted in history. Its old credits still expire.
            for tally in oldTallies.all where !names.contains(tally.name) {
                let key = "counts:" + tally.name
                guard !keepingCounts.contains(key) else { continue }
                try await session.resetTally(tally.name, for: guild)
                try await session.displaceLocalCredits(guild: guild, item: key)
            }
        }
        return names
    }

    private func applyState(_ text: String, data: ActivityDataFile, guild: UInt64, version: SyncVersion,
                            now: Date, inventory: SyncInventory, pending: Set<String>, pendingResets: Set<String>,
                            isSelf: Bool, forgotten: inout Set<UInt64>) async throws {
        // A late snapshot must preserve individual replacements we have already seen from its future.
        let newer = try await session.newerKeys(than: version, guild: guild)
        let keep = pending.union(newer)
        let keepActivity = newer.union(pendingResets)
        let channelTallies = try await applySettings(text, guild: guild, inventory: inventory,
                                                    write: !keep.contains("settings"), keepingCounts: keepActivity,
                                                    newerSettings: newer.contains("settings"))
        try await session.clearDeferredTallyCounts(guild: guild, keeping: keepActivity)
        try await session.displaceLocalCredits(guild: guild, keeping: keepActivity)
        var replacement = data
        if keep.contains("pause") { replacement.pause = nil }
        let liveTallies = Set(try await storedTallies(for: guild).all.map(\.name))
        for name in liveTallies {
            if keepActivity.contains("counts:" + name) || !channelTallies.contains(name) {
                replacement.tallies?[name] = nil
            } else if replacement.tallies?[name] == nil {
                try await session.resetTally(name, for: guild)
            }
        }
        for (name, counts) in data.tallies ?? [:] where !liveTallies.contains(name) {
            replacement.tallies?[name] = nil
            let key = "counts:" + name
            if !counts.isEmpty, channelTallies.contains(name), !keepActivity.contains(key),
               try await session.channelHas(key, guild: guild) {
                try await session.replaceDeferredTallyCounts(counts, for: name, guild: guild)
            }
        }
        let pendingEnlistments = pending.subtracting(keepActivity).filter { $0.hasPrefix("dossier:") }
        if !pendingEnlistments.isEmpty {
            let oldest = try Self.day(at: now) - 89
            let people = try await session.people(for: guild)
            let updatedDays = people.compactMap { user, _ -> (UInt64, [Int: DossierTotals])? in
                guard pendingEnlistments.contains("dossier:\(user)") else { return nil }
                return (user, data.dossiers?[user]?.days.filter { $0.key >= oldest } ?? [:])
            }
            try await session.replaceDossierDays(updatedDays, for: guild)
        }
        // Track absence, too. A newer deletion must not be resurrected by this snapshot.
        for user in data.dossiers?.keys ?? [:].keys where keep.contains("dossier:\(user)") {
            replacement.dossiers?[user] = nil
        }
        for user in data.raads?.keys ?? [:].keys where keep.contains("raads:\(user)") {
            replacement.raads?[user] = nil
        }
        let keepDossier: @Sendable (UInt64) -> Bool = { data.dossiers?[$0] != nil || keep.contains("dossier:\($0)") }
        try await session.deleteOmittedActivity(
            for: guild, now: now, keepingDossier: keepDossier,
            keepingScore: { data.raads?[$0] != nil || keep.contains("raads:\($0)") }
        )
        try await retireQueuedRecords(guild: guild, forgotten: &forgotten) { !keepDossier($0) }
        try await applyActivity(replacement, for: guild, now: now, apply: true, local: false,
                                preserveDossierEnlistments: isSelf)
        let enlisted = Set((data.dossiers?.keys ?? [:].keys).map(String.init))
        try await session.replaceChannelItems("dossier:", keys: enlisted, guild: guild, newer: newer)
    }
}
