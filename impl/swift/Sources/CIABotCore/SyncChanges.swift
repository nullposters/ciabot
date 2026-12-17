import Foundation

/// Deltas describe a particular message. For everything else retain the key and read
/// the most recent committed value when the sender prepares an attachment.
enum SyncChange: Sendable {
    case settings, pause, counts(String), dossier(UInt64, includeDays: Bool), raads(UInt64)
    case delta(SyncEvent)

    var key: String {
        switch self {
        case .settings: "settings"
        case .pause: "pause"
        case let .counts(name), let .delta(.count(name, _, _, _)): "counts:" + name
        case let .dossier(user, _), let .delta(.record(user, _, _, _)): "dossier:\(user)"
        case .raads(let user): "raads:\(user)"
        case .delta: preconditionFailure("Only count and record are deltas")
        }
    }
}

package struct SyncBatch: Sendable {
    fileprivate let id = UUID()
    package let data: Data
}

/// Confined to the store's connection lock. A failed send retains the exact bytes
/// while later edits accumulate separately, even for a key in the in-flight batch.
struct SyncSession {
    let guild, channel: UInt64
    let now: @Sendable () -> Date
    var inFlight: SyncBatch?
    var deltas = ArraySlice<SyncChange>()
    var replacements: [String: SyncChange] = [:]

    var pendingKeys: Set<String> {
        Set(replacements.keys).union(deltas.map(\.key))
    }

    mutating func append(_ change: SyncChange) {
        switch change {
        case .delta: deltas.append(change)
        case let .dossier(user, _) where replacements[change.key] != nil:
            // A forget followed by re-enlistment must also clear the old days on peers.
            replacements[change.key] = .dossier(user, includeDays: true)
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

    private func outgoing(_ change: SyncChange, guild: UInt64, now: Date) async throws -> SyncEvent? {
        switch change {
        case .delta(let event): return event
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
        case let .dossier(user, includeDays):
            let person = try await storedPerson(guild: guild, user: user)
            var recorded: [Int: DossierTotals]?
            if includeDays && person != nil {
                let today = try Self.day(at: now)
                recorded = try await days(guild: guild, user: user, from: today - 89, through: today)
            }
            return .dossier(user: user, enlisted: person?.enlistedAt, days: recorded)
        case .raads(let user):
            return try await .raads(user: user, score: storedRaadsScore(for: guild, user: user))
        }
    }

    package func nextSyncBatch(guild: UInt64, now: Date) async throws -> SyncBatch? {
        try await transaction(writing: false) {
            guard let session = syncSession, session.guild == guild else { return nil }
            if let batch = session.inFlight { return batch }

            // A newly created tally or enlistment must reach the peer before the first
            // delta that depends on it. Put those declarations in a separate earlier post.
            let deltaKeys = Set(session.deltas.map(\.key))
            let declaresTally = deltaKeys.contains { $0.hasPrefix("counts:") }
            let declarations = session.replacements.values.filter { change in
                switch change {
                case .settings: return declaresTally
                case .dossier(_, false): return deltaKeys.contains(change.key)
                default: return false
                }
            }
            let changes: [SyncChange]
            if declarations.isEmpty {
                changes = Array(session.deltas.prefix(1_000)) + session.replacements.values.sorted {
                    if case .settings = $1 { return false }
                    if case .settings = $0 { return true }
                    return $0.key < $1.key
                }
            } else {
                changes = declarations.sorted { $0.key < $1.key }
            }
            var events = [SyncEvent]()
            var bytes = try SyncEnvelope.encode(guild: guild, events: []).count
            var deltaCount = 0
            var consumed = [String]()
            for change in changes {
                if events.count == 1_000 { break }
                if let event = try await outgoing(change, guild: guild, now: now) {
                    let size = try SyncEnvelope.encodeEvent(event).count + (events.isEmpty ? 0 : 1)
                    guard size <= ActivityDataFile.maxBytes - bytes else {
                        if events.isEmpty { throw TransferError("A sync event exceeds the 8 MiB attachment limit.") }
                        break
                    }
                    bytes += size
                    events.append(event)
                }
                if case .delta = change { deltaCount += 1 }
                else { consumed.append(change.key) }
            }
            let batch = events.isEmpty ? nil : try SyncBatch(data: SyncEnvelope.encode(guild: guild, events: events))
            if deltaCount == session.deltas.count { syncSession?.deltas = [] }
            else { syncSession?.deltas.removeFirst(deltaCount) }
            for key in consumed { syncSession?.replacements[key] = nil }
            syncSession?.inFlight = batch
            return batch
        }
    }

    package func acknowledgeSync(_ batch: SyncBatch) async {
        await acquireConnection()
        defer { releaseConnection() }
        if syncSession?.inFlight?.id == batch.id { syncSession?.inFlight = nil }
    }

    /// A nil result asks the serialized sender to finish ordinary sends first.
    package func syncPushData(guild: UInt64, now: Date) async throws -> Data? {
        try await transaction(writing: false) {
            guard let session = syncSession, session.guild == guild else { throw StoreError.unknownGuild(guild) }
            guard session.inFlight == nil, session.deltas.isEmpty, session.replacements.isEmpty else { return nil }
            let snapshot = try await storedActivity(for: guild, includeDossiers: true, now: now)
            let document = try SettingsFile.encode(snapshot.settings, snapshot.tallies)
            _ = try snapshot.data.encode() // Same refusal as a data export, before checking the entire attachment.
            return try SyncEnvelope.encode(guild: guild, events: [
                .state(settings: String(decoding: document, as: UTF8.self), data: snapshot.data)
            ])
        }
    }
}
