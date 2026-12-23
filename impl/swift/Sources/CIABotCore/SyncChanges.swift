import Foundation

/// Deltas describe a particular message. For everything else retain the key and read
/// the most recent committed value when the sender prepares an attachment.
enum SyncChange: Sendable {
    case settings, pause, counts(String), raads(UInt64, deleted: Bool = false)
    case dossier(UInt64, includeDays: Bool), forget(UInt64), reenlist(UInt64, includeDays: Bool)
    case delta(SyncEvent, generation: UUID? = nil)

    var key: String {
        switch self {
        case .settings: "settings"
        case .pause: "pause"
        case let .counts(name), let .delta(.count(name, _, _, _), _): "counts:" + name
        case let .dossier(user, _), let .forget(user), let .reenlist(user, _),
             let .delta(.record(user, _, _, _), _): "dossier:\(user)"
        case .raads(let user, _): "raads:\(user)"
        case .delta: preconditionFailure("Only count and record are deltas")
        }
    }
}

package struct SyncBatch: Sendable {
    package let id = UUID()
    package fileprivate(set) var data: Data
    fileprivate var replacements: Set<String>
    fileprivate var resets: Set<String>
    fileprivate var dossierSnapshots: Set<String>
    fileprivate(set) var records: [(user: UInt64, message: UInt64)]
    fileprivate(set) var submitted = false
    fileprivate var withdrawn = Set<UInt64>()

    package var hasRecords: Bool { !records.isEmpty }
}

/// One finite pass over the queue. The snapshot, if requested, shares its cutoff.
package struct SyncDelivery: Sendable {
    package let batches: [SyncBatch]
    let snapshot: Data?
    fileprivate let withdrawalID: UUID
}

/// Confined to the store's connection lock. New edits accumulate separately from frozen batches.
struct SyncSession {
    let guild, channel: UInt64
    let now: @Sendable () -> Date
    var prepared = ArraySlice<SyncBatch>()
    var deltas = ArraySlice<SyncChange>()
    var replacements: [String: SyncChange] = [:]
    var withdrawalID = UUID()
    var recordsBeforeForget = [SyncChange]()
    var pendingWithdrawal: (post: UInt64, users: Set<UInt64>)?
    // A POST receipt can arrive before an earlier peer event is read.
    var sentReplacements: [String: UInt64] = [:]
    var sentResets: [String: UInt64] = [:]

    mutating func discardRecords(for users: Set<UInt64>) {
        guard !users.isEmpty else { return }
        deltas.removeAll { change in
            guard case let .delta(.record(user, _, _, _), _) = change else { return false }
            return users.contains(user)
        }
        // A receipt may still arrive. Only change the payload once we know it needs sending.
        for index in prepared.indices {
            let withdrawn = prepared[index].records.filter { users.contains($0.user) }.map(\.message)
            prepared[index].withdrawn.formUnion(withdrawn)
        }
    }

    func pendingReplacementKeys(after message: UInt64) -> Set<String> {
        var keys = Set(replacements.keys)
        for batch in prepared { keys.formUnion(batch.replacements) }
        for (key, id) in sentReplacements where id > message { keys.insert(key) }
        return keys
    }

    func pendingResetKeys(after message: UInt64) -> Set<String> {
        var keys = Set<String>()
        for (key, change) in replacements {
            switch change {
            case .counts, .forget, .reenlist, .dossier(_, true): keys.insert(key)
            default: break
            }
        }
        for batch in prepared { keys.formUnion(batch.resets) }
        for (key, id) in sentResets where id > message { keys.insert(key) }
        return keys
    }

    fileprivate func withdrawnDossierSnapshots(in batch: SyncBatch) -> Set<String> {
        batch.dossierSnapshots.filter { key in
            switch replacements[key] {
            case .forget, .reenlist: true
            default: false
            }
        }
    }

    mutating func append(_ change: SyncChange) {
        switch change {
        case .delta: deltas.append(change)
        case .forget, .raads(_, true):
            withdrawalID = UUID()
            replacements[change.key] = change
        case let .dossier(user, includeDays):
            switch replacements[change.key] {
            case .forget:
                // Keep old records ahead of the deletion, even across several forgets in one flush.
                deltas.removeAll { delta in
                    guard case .delta(.record(user, _, _, _), _) = delta else { return false }
                    recordsBeforeForget.append(delta)
                    return true
                }
                replacements[change.key] = .reenlist(user, includeDays: includeDays)
            case .reenlist:
                // A subsequent import still needs the deletion.
                replacements[change.key] = .reenlist(user, includeDays: true)
            default: replacements[change.key] = change
            }
        default: replacements[change.key] = change
        }
    }
}

extension GuildStore {
    func stage(_ change: SyncChange, guild: UInt64) {
        if syncSession?.guild == guild { stagedChanges.append(change) }
    }

    private func settingsDocument(guild: UInt64) async throws -> String {
        let settings = try await requireSettings(for: guild)
        let tallies = try await storedTallies(for: guild)
        return try String(decoding: SettingsFile.encode(settings, tallies), as: UTF8.self)
    }

    private struct OutgoingValues {
        let people: [UInt64: DossierEnlistment]
        let days: [UInt64: [Int: DossierTotals]]
        let scores: [UInt64: Int]
    }

    // Only look up the members in this page of changes, within the delivery's read transaction.
    private func outgoingValues(for changes: ArraySlice<SyncChange>, guild: UInt64, now: Date) async throws -> OutgoingValues {
        try Task.checkCancellation()
        var personUsers = Set<UInt64>(), dayUsers = Set<UInt64>()
        var scoreUsers = [UInt64]()
        for change in changes {
            switch change {
            case let .dossier(user, includeDays):
                personUsers.insert(user)
                if includeDays { dayUsers.insert(user) }
            case let .reenlist(user, _): personUsers.insert(user)
            case let .raads(user, _): scoreUsers.append(user)
            default: break
            }
        }
        let people = try await session.people(for: Array(personUsers), guild: guild)
        let dayUsersWithPeople = dayUsers.filter { people[$0] != nil }
        var days = [UInt64: [Int: DossierTotals]]()
        if !dayUsersWithPeople.isEmpty {
            // Imported dossier replacements also replicate future days.
            let today = try Self.day(at: now)
            days = try await session.days(for: Array(dayUsersWithPeople), guild: guild, from: today - 89)
        }
        let scores = try await session.raadsScores(for: scoreUsers, guild: guild)
        return OutgoingValues(people: people, days: days, scores: scores)
    }

    private func outgoing(_ change: SyncChange, guild: UInt64, now: Date, values: OutgoingValues) async throws -> SyncEvent? {
        switch change {
        case .delta(let event, _): return event
        case .settings: return try await .settings(settingsDocument(guild: guild))
        case .pause:
            let settings = try await requireSettings(for: guild)
            if settings.pausedForever { return .pause(.forever) }
            if let until = settings.pausedUntil, until > now { return .pause(.until(until)) }
            return .pause(.cleared)
        case .counts(let name):
            do { _ = try await requireTally(name, for: guild) }
            catch StoreError.unknownTally { return nil }
            return try await .counts(tally: name, counts: countMap(name, guild: guild))
        case .forget(let user): return .dossier(user: user, enlisted: nil, days: nil)
        case .reenlist(let user, _), .dossier(let user, false):
            guard let person = values.people[user] else { return nil }
            return .dossier(user: user, enlisted: person.enlistedAt, days: nil)
        case .dossier(let user, true):
            guard let person = values.people[user] else { return nil }
            return .dossier(user: user, enlisted: person.enlistedAt, days: values.days[user] ?? [:])
        case .raads(let user, _): return .raads(user: user, score: values.scores[user])
        }
    }

    /// Serialize a finite set of changes. A later edit always belongs to a later pass,
    /// including an edit to a key we are about to send. Only commit the queue handoff
    /// after the database read transaction has succeeded.
    package func prepareSyncDelivery(guild: UInt64, now: Date, push: Bool = false,
                                     diagnostic: @Sendable (String) -> Void = { _ in }) async throws -> SyncDelivery {
        var frozen: [SyncBatch]?
        return try await transaction(writing: false, afterCommit: {
            if let frozen {
                syncSession?.prepared = frozen[...]
                syncSession?.deltas = []
                syncSession?.replacements.removeAll()
                syncSession?.recordsBeforeForget.removeAll()
            }
        }) {
            guard let current = syncSession, current.guild == guild else { throw StoreError.unknownGuild(guild) }
            if !current.prepared.isEmpty {
                guard !push else { throw TransferError("A previous sync upload is still pending.") }
                return SyncDelivery(batches: Array(current.prepared), snapshot: nil, withdrawalID: current.withdrawalID)
            }
            let batches = try await encodeChanges(current, now: now, diagnostic: diagnostic)
            let snapshot = push ? try await snapshotData(current, now: now) : nil
            frozen = batches
            return SyncDelivery(batches: batches, snapshot: snapshot, withdrawalID: current.withdrawalID)
        }
    }

    /// The ordinary batches can take time to send. A member may have withdrawn
    /// data in the meantime, even if they have since created a new record.
    package func syncSnapshotData(for delivery: SyncDelivery) async throws -> Data {
        await acquireConnection()
        defer { releaseConnection() }
        guard let data = delivery.snapshot, syncSession?.withdrawalID == delivery.withdrawalID else {
            throw TransferError("A member deleted data during the push. Retry with a fresh snapshot.")
        }
        return data
    }

    private func encodeChanges(_ current: SyncSession, now: Date,
                               diagnostic: @Sendable (String) -> Void) async throws -> [SyncBatch] {
        guard !current.deltas.isEmpty || !current.replacements.isEmpty else { return [] }
        let guild = current.guild
        let overhead = try SyncEnvelope.encode(guild: guild, events: []).count
        var bytes = overhead
        var events = [SyncEvent]()
        var generations: [Int: UUID] = [:]
        var replacements = Set<String>(), resets = Set<String>(), dossierSnapshots = Set<String>()
        var batches = [SyncBatch]()

        func finish() throws {
            guard !events.isEmpty else { return }
            let records = events.compactMap { event -> (UInt64, UInt64)? in
                if case .record(let user, let message, _, _) = event { return (user, message) }
                return nil
            }
            let data = try SyncEnvelope.encode(guild: guild, events: events, dossierGenerations: generations)
            batches.append(SyncBatch(data: data, replacements: replacements, resets: resets,
                                     dossierSnapshots: dossierSnapshots, records: records))
            events.removeAll(keepingCapacity: true)
            generations.removeAll(keepingCapacity: true)
            replacements.removeAll()
            resets.removeAll()
            dossierSnapshots.removeAll()
            bytes = overhead
        }

        let deltaKeys = Set(current.deltas.map(\.key))
        let oldRecordKeys = Set(current.recordsBeforeForget.map(\.key))
        let reenlistmentsWithOldRecords = current.replacements.compactMap { key, change -> String? in
            guard case .reenlist = change, oldRecordKeys.contains(key) else { return nil }
            return key
        }
        let existingDeclarations = try await session.channelItems(reenlistmentsWithOldRecords, guild: guild)
        let declaresTally = deltaKeys.contains { $0.hasPrefix("counts:") }
        let tallyNames = if current.replacements["settings"] != nil {
            Set(try await storedTallies(for: guild).all.map(\.name))
        } else { Set<String>() }
        let removedTallyKeys = current.replacements.values.compactMap { change -> String? in
            guard case .counts(let name) = change, !tallyNames.contains(name) else { return nil }
            return change.key
        }
        var originalDeclarations = [SyncChange]()
        var beforeDeclarations = current.recordsBeforeForget
        var afterDeclarations = current.deltas
        var declarations = [SyncChange](), remaining = [SyncChange]()
        for change in current.replacements.values.sorted(by: { $0.key < $1.key }) {
            switch change {
            case .settings where declaresTally:
                // One settings file can delete a tally and introduce another. Peers must
                // see the old sources before deletion and the new definition before credit.
                afterDeclarations = []
                for delta in current.deltas {
                    if case let .delta(.count(name, _, _, _), _) = delta, !tallyNames.contains(name) {
                        beforeDeclarations.append(delta)
                    } else { afterDeclarations.append(delta) }
                }
                declarations.append(change)
            case .settings: remaining.insert(change, at: 0)
            case let .reenlist(user, includeDays):
                // If the first enlistment never reached the channel, peers need a file
                // to remember the old record IDs before the deletion clears those days.
                if oldRecordKeys.contains(change.key), !existingDeclarations.contains(change.key) {
                    originalDeclarations.append(.dossier(user, includeDays: false))
                }
                declarations.append(change)
                if includeDays { remaining.append(.dossier(user, includeDays: true)) }
            case let .dossier(user, includeDays) where deltaKeys.contains(change.key):
                // Peers must remember each record's source before installing the imported totals.
                declarations.append(.dossier(user, includeDays: false))
                if includeDays { remaining.append(change) }
            default: remaining.append(change)
            }
        }
        func append(_ event: SyncEvent, for change: SyncChange, values: OutgoingValues) throws {
            // Peers must see a real deletion even when the new enlistment has the same
            // timestamp. Keep it adjacent to the declaration across both batch limits.
            let generation: UUID?
            switch change {
            case .delta(_, let id): generation = id
            case .reenlist(let user, _): generation = values.people[user]?.syncGeneration
            default: generation = nil
            }
            var deletion: SyncEvent?
            // A score may be refreshed before upload. Its largest JSON value is null.
            let sizedEvent: SyncEvent
            if case let .raads(user, _) = event { sizedEvent = .raads(user: user, score: nil) }
            else { sizedEvent = event }
            var size = try SyncEnvelope.encodeEvent(sizedEvent, generation: generation).count
            if case .reenlist(let user, _) = change {
                let forget = SyncEvent.dossier(user: user, enlisted: nil, days: nil)
                size += try SyncEnvelope.encodeEvent(forget).count + 1
                deletion = forget
            }
            guard size <= ActivityDataFile.maxBytes - overhead else {
                let kind = change.key.prefix { $0 != ":" }
                diagnostic("Sync skipped a \(kind) event over 8 MiB. Reduce the activity data and run sync push.")
                return
            }
            let eventCount = deletion == nil ? 1 : 2
            if events.count + eventCount > 1_000 || bytes + size + (events.isEmpty ? 0 : 1) > ActivityDataFile.maxBytes {
                try finish()
            }
            bytes += size + (events.isEmpty ? 0 : 1)
            if let deletion {
                events.append(deletion)
                resets.insert(change.key)
            }
            generations[events.count] = generation
            events.append(event)
            switch event {
            case .count, .record: return
            // The settings event carries the reset when a deleted tally has no counts event of its own.
            case .settings: resets.formUnion(removedTallyKeys)
            case .dossier(_, _, .some):
                dossierSnapshots.insert(change.key)
                resets.insert(change.key)
            case .counts, .dossier(_, nil, _): resets.insert(change.key)
            default: break
            }
            replacements.insert(change.key)
        }

        let ordered = originalDeclarations + beforeDeclarations + declarations + afterDeclarations + remaining
        let declarationsEnd = originalDeclarations.count + beforeDeclarations.count + declarations.count
        for page in StoreSession.importBatches(ordered) {
            let values = try await outgoingValues(for: page, guild: guild, now: now)
            for index in page.indices {
                if index == originalDeclarations.count || index == declarationsEnd { try finish() }
                try Task.checkCancellation()
                let change = page[index]
                let event: SyncEvent
                do {
                    guard let value = try await outgoing(change, guild: guild, now: now, values: values) else { continue }
                    event = value
                } catch let error as TransferError {
                    guard case .settings = change else { throw error }
                    diagnostic("Sync skipped settings. \(error.description) Reduce the settings export and run sync push.")
                    continue
                }
                try append(event, for: change, values: values)
            }
        }
        try finish()
        return batches
    }

    package func nextSyncBatch(guild: UInt64, now: Date) async throws -> SyncBatch? {
        guard syncSession?.guild == guild else { return nil }
        return try await prepareSyncDelivery(guild: guild, now: now).batches.first
    }

    /// Recheck the oldest batch before each POST. A dossier withdrawal or a newer
    /// score edit may have committed while the sender held its copy.
    package func syncUploadData(for batch: SyncBatch, uncertain: Bool) async throws -> Data? {
        await acquireConnection()
        do {
            try await reconcileSyncWithdrawal()
        } catch {
            releaseConnection()
            throw error
        }
        guard let current = syncSession, let first = current.prepared.first, first.id == batch.id else {
            releaseConnection()
            throw CancellationError()
        }
        let refreshScores = !uncertain && first.replacements.contains { key in
            if case .raads? = current.replacements[key] { return true }
            return false
        }
        if first.withdrawn.isEmpty, current.withdrawnDossierSnapshots(in: first).isEmpty, !refreshScores {
            if !first.records.isEmpty, let index = syncSession?.prepared.startIndex {
                syncSession?.prepared[index].submitted = true
            }
            releaseConnection()
            // The prepared copy may have been revised before the uncertain POST.
            return first.data
        }
        releaseConnection()
        guard !uncertain else { throw TransferError("Waiting for the previous sync upload receipt.") }

        var revised: SyncBatch?
        return try await transaction(writing: !first.records.isEmpty, afterCommit: {
            if let revised, let index = syncSession?.prepared.startIndex {
                syncSession?.prepared[index] = revised
            }
        }) {
            guard let current = syncSession, var next = current.prepared.first, next.id == batch.id,
                  let envelope = SyncEnvelope.decode(next.data, guild: current.guild) else { throw StoreError.invalidStoredValue }
            let refreshed = Set(envelope.events.compactMap { event -> UInt64? in
                guard case let .raads(user, _) = event,
                      case .raads? = current.replacements[SyncChange.raads(user).key] else { return nil }
                return user
            })
            let scores = try await session.raadsScores(for: Array(refreshed), guild: current.guild)
            let withdrawnSnapshots = current.withdrawnDossierSnapshots(in: next)
            var events = [SyncEvent]()
            var generations: [Int: UUID] = [:]
            for (index, event) in envelope.events.enumerated() {
                if case let .record(_, message, _, _) = event, next.withdrawn.contains(message) { continue }
                // The later queue still carries the deletion in order after any old records.
                if case .dossier(let user, _, .some) = event,
                   withdrawnSnapshots.contains(SyncChange.forget(user).key) { continue }
                generations[events.count] = envelope.dossierGenerations[index]
                if case let .raads(user, _) = event, refreshed.contains(user) {
                    // Keep the edit queued beyond this pass's cutoff, including past any captured snapshot.
                    events.append(.raads(user: user, score: scores[user]))
                } else {
                    events.append(event)
                }
            }
            if !next.withdrawn.isEmpty {
                try await session.retireDossierCredits(guild: current.guild, messages: Array(next.withdrawn))
            }
            guard !events.isEmpty else { return nil }
            next.data = try SyncEnvelope.encode(guild: current.guild, events: events, dossierGenerations: generations)
            let withdrawn = next.withdrawn
            next.records.removeAll { withdrawn.contains($0.message) }
            next.withdrawn.removeAll()
            // The encoder puts declarations and days replacements for the same user in separate batches.
            next.dossierSnapshots.subtract(withdrawnSnapshots)
            next.replacements.subtract(withdrawnSnapshots)
            next.resets.subtract(withdrawnSnapshots)
            next.submitted = true
            revised = next
            return next.data
        }
    }

    /// A definite refusal puts the batch back in the unsent queue. A deletion may
    /// have arrived while the request was in flight.
    package func rejectSyncUpload(_ batch: SyncBatch) async throws {
        guard !batch.records.isEmpty else { return }
        try await transaction(afterCommit: {
            if syncSession?.prepared.first?.id == batch.id, let index = syncSession?.prepared.startIndex {
                syncSession?.prepared[index].submitted = false
            }
        }) {
            guard let current = syncSession, let first = current.prepared.first, first.id == batch.id else { return }
            try await session.retireDossierCredits(guild: current.guild, messages: Array(first.withdrawn))
        }
    }

    package func acknowledgeSync(_ batch: SyncBatch, message: UInt64? = nil) async {
        await acquireConnection()
        defer { releaseConnection() }
        guard let first = syncSession?.prepared.first, first.id == batch.id else { return }
        syncSession?.prepared.removeFirst()
        if syncSession?.prepared.isEmpty == true { syncSession?.prepared = [] }
        if let message {
            for key in first.replacements { syncSession?.sentReplacements[key] = message }
            for key in first.resets { syncSession?.sentResets[key] = message }
        }
    }

    package func finishSyncRead(through cursor: UInt64) async {
        await acquireConnection()
        defer { releaseConnection() }
        guard var current = syncSession else { return }
        current.sentReplacements = current.sentReplacements.filter { $0.value > cursor }
        current.sentResets = current.sentResets.filter { $0.value > cursor }
        syncSession = current
    }

    /// A standalone snapshot is available once all ordinary sends have drained.
    package func syncPushData(guild: UInt64, now: Date) async throws -> Data? {
        try await transaction(writing: false) {
            guard let current = syncSession, current.guild == guild else { throw StoreError.unknownGuild(guild) }
            guard current.prepared.isEmpty, current.deltas.isEmpty, current.replacements.isEmpty else { return nil }
            return try await snapshotData(current, now: now)
        }
    }

    private func snapshotData(_ current: SyncSession, now: Date) async throws -> Data {
        var snapshot = try await storedActivity(for: current.guild, includeDossiers: true, now: now)
        if !current.deltas.isEmpty {
            try await includeDisplacedCredits(current, in: &snapshot.data, now: now)
        }
        let document = try SettingsFile.encode(snapshot.settings, snapshot.tallies)
        _ = try snapshot.data.encode()
        return try SyncEnvelope.encode(guild: current.guild, events: [
            .state(settings: String(decoding: document, as: UTF8.self), data: snapshot.data)
        ])
    }

    /// An earlier peer reset may already have removed a queued local credit. Its
    /// ordinary post precedes this state, so the state must include it exactly once.
    private func includeDisplacedCredits(_ current: SyncSession, in data: inout ActivityDataFile, now: Date) async throws {
        let rows = try await session.database.query("""
            SELECT pending_item, message FROM sync_seen
            WHERE guild = $1 AND pending_item IS NOT NULL AND displaced = 1
            """, [.id(current.guild)])
        guard !rows.isEmpty else { return }
        let resets = current.pendingResetKeys(after: .max)
        var displaced: [String: Set<UInt64>] = [:]
        for row in rows {
            guard let key = row.column("pending_item")?.string, !resets.contains(key),
                  let id = row.column("message")?.string.flatMap(UInt64.init),
                  SyncRoleProtocol.timestamp(of: id) >= now - 14 * 86_400 else { continue }
            displaced[key, default: []].insert(id)
        }
        let today = try Self.day(at: now)
        for change in current.deltas {
            switch change {
            case let .delta(.count(name, user, message, at), _):
                guard displaced[change.key]?.remove(message) != nil, data.tallies?[name] != nil else { continue }
                let previous = data.tallies?[name]?[user]
                let count = previous?.total ?? 0
                guard count < .max else { throw StoreError.invalidStoredValue }
                data.tallies?[name]?[user] = .init(total: count + 1, lastCountedAt: max(previous?.lastCountedAt ?? at, at))
            case let .delta(.record(user, message, day, totals), _):
                guard displaced[change.key]?.remove(message) != nil, (today - 89...today).contains(day),
                      let person = data.dossiers?[user] else { continue }
                var days = person.days
                try days[day, default: .init()].add(totals)
                data.dossiers?[user] = .init(enlistedAt: person.enlistedAt, days: days)
            default: break
            }
        }
    }
}
