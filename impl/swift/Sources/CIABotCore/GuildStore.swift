import Foundation

package actor GuildStore {
    package enum StoreError: Error, Equatable {
        case closed
        case unknownGuild(UInt64)
        case unknownTally(String)
        case cannotRenameTally
        case invalidTimestamp
        case invalidStoredValue
        /// The write may have succeeded even though its commit was not confirmed.
        case uncertainWrite
        /// The commit of the preliminary guild observation could not be confirmed.
        case uncertainObservation
    }

    let session: StoreSession
    var syncSession: SyncSession?
    // Held under the same reservation as the transaction. Publish only on confirmed commit.
    var stagedChanges: [SyncChange] = []
    private var isRetired = false
    private var inUse = false
    private var waiters: [() -> Void] = []

    init(database: any StoreDatabase) {
        session = StoreSession(database: database)
    }

    package static func open(settings: StartupSettings) async throws -> GuildStore {
        try await open(location: settings.databaseLocation)
    }

    package static func open(location: DatabaseLocation) async throws -> GuildStore {
        switch location {
        case .sqlite(let path):
            GuildStore(database: try await SQLiteStoreDatabase.open(path: path))
        case .postgresql(let connection):
            try await open(postgresql: connection)
        }
    }

    static func open(postgresql connection: PostgreSQLConnection, schema: String = "ciabot") async throws -> GuildStore {
        GuildStore(database: try await PostgreSQLDatabase.open(connection, schema: schema))
    }

    package static func startupDiagnostic(for error: any Error) -> String {
        if let failure = error as? PostgreSQLStoreError { return failure.description }
        return "Could not open the SQLite guild store. Check CIABOT_DB and its directory."
    }

    package static func probe(location: DatabaseLocation) async throws {
        switch location {
        case .sqlite(let path):
            try await SQLiteStoreDatabase.probe(path: path)
        case .postgresql(let connection):
            try await PostgreSQLDatabase.probe(connection)
        }
    }

    package func close() async throws {
        await acquireConnection()
        defer { releaseConnection() }
        guard !isRetired else { return }
        isRetired = true
        try await session.database.close()
    }

    /// Only inserting a new guild seeds tallies. An existing guild can intentionally have none.
    @discardableResult
    package func observe(_ guildID: UInt64) async throws -> GuildSettings {
        do {
            return try await transaction {
                if let existing = try await storedSettings(for: guildID) { return existing }
                let settings = GuildSettings.defaults
                try await session.insertGuild(guildID, settings: settings)
                for tally in TallyDefinitions.defaults.all {
                    try await session.insertTally(tally, for: guildID)
                }
                return settings
            }
        } catch StoreError.uncertainWrite {
            throw StoreError.uncertainObservation
        }
    }

    package func settings(for guildID: UInt64) async throws -> GuildSettings {
        try await transaction(writing: false) {
            try await requireSettings(for: guildID)
        }
    }

    @discardableResult
    package func updateSettings<Result: Sendable>(
        for guildID: UInt64, _ edit: @Sendable (inout GuildSettings) throws -> Result
    ) async throws -> Result {
        try await transaction {
            let previous = try await requireSettings(for: guildID)
            var settings = previous
            let result = try edit(&settings)
            try settings.validate(guildID: guildID)
            try await saveSettings(settings, for: guildID)
            if syncSession?.guild == guildID {
                if settings.pausedUntil != previous.pausedUntil || settings.pausedForever != previous.pausedForever {
                    stage(.pause, guild: guildID)
                }
                settings.pausedUntil = previous.pausedUntil
                settings.pausedForever = previous.pausedForever
                if try Self.different(settings, previous) { stage(.settings, guild: guildID) }
            }
            return result
        }
    }

    package struct TallySnapshot: Sendable {
        let definitions: TallyDefinitions
        fileprivate let generations: [String: String]
    }

    func tallySnapshot(for guildID: UInt64) async throws -> TallySnapshot {
        try await transaction(writing: false) { try await storedTallySnapshot(for: guildID) }
    }

    private func storedTallySnapshot(for guildID: UInt64) async throws -> TallySnapshot {
        let rows = try await session.tallies(for: guildID)
        let definitions = try TallyDefinitions(rows.map(\.definition))
        let generations = Dictionary(uniqueKeysWithValues: rows.map { ($0.definition.name, $0.generation) })
        return TallySnapshot(definitions: definitions, generations: generations)
    }

    package func tallies(for guildID: UInt64) async throws -> TallyDefinitions {
        try await tallySnapshot(for: guildID).definitions
    }

    func storedTallies(for guildID: UInt64) async throws -> TallyDefinitions {
        try await storedTallySnapshot(for: guildID).definitions
    }

    /// Run planning against one consistent snapshot, and optionally save the plan under the same lock.
    package func editConfiguration<Result: Sendable>(
        for guildID: UInt64, apply: Bool,
        _ edit: @Sendable (inout GuildSettings, inout TallyDefinitions) throws -> Result
    ) async throws -> Result {
        try await transaction(writing: apply) {
            let previous = try await requireSettings(for: guildID)
            let oldTallies = try await storedTallies(for: guildID)
            var settings = previous
            var tallies = oldTallies
            let result = try edit(&settings, &tallies)
            settings.pausedUntil = previous.pausedUntil
            settings.pausedForever = previous.pausedForever
            try settings.validate(guildID: guildID)
            guard apply else { return result }
            try await saveConfiguration(settings, tallies, previous: previous, oldTallies: oldTallies,
                                        guildID: guildID, local: true)
            return result
        }
    }

    private static func different<T: Encodable>(_ first: T, _ second: T) throws -> Bool {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        return try encoder.encode(first) != encoder.encode(second)
    }

    func saveConfiguration(_ settings: GuildSettings, _ tallies: TallyDefinitions, previous: GuildSettings,
                           oldTallies: TallyDefinitions, guildID: UInt64, local: Bool) async throws {
        let changeSettings = try Self.different(previous, settings)
        let changeTallies = try Self.different(oldTallies.all, tallies.all)
        if changeSettings { try await saveSettings(settings, for: guildID) }
        if changeTallies {
            let names = Set(tallies.all.map(\.name))
            for removed in oldTallies.all where !names.contains(removed.name) {
                try await session.deleteTally(removed.name, for: guildID)
                if local {
                    try await session.clearPendingTallyCooldowns(removed.name, guild: guildID)
                    stage(.counts(removed.name), guild: guildID)
                } else {
                    // Deletion cascades to the counts. A later definition can reuse this name
                    // before a locally credited message reaches its place in channel history.
                    try await session.displaceLocalCredits(guild: guildID, item: "counts:" + removed.name)
                }
            }
            // Reorder retained tallies without replacing their generation or counts.
            let previousNames = Set(oldTallies.all.map(\.name))
            for tally in tallies.all {
                try await session.reorderTally(tally, for: guildID)
                if !previousNames.contains(tally.name) {
                    try await session.restoreDeferredTallyCredits(tally.name, guild: guildID)
                }
            }
        }
        if local && (changeSettings || changeTallies) { stage(.settings, guild: guildID) }
    }

    func saveSettings(_ settings: GuildSettings, for guildID: UInt64) async throws {
        try await session.saveSettings(settings, for: guildID)
    }

    func requireSettings(for guildID: UInt64) async throws -> GuildSettings {
        guard let settings = try await storedSettings(for: guildID) else { throw StoreError.unknownGuild(guildID) }
        return settings
    }

    private func storedSettings(for guildID: UInt64) async throws -> GuildSettings? {
        guard let settings = try await session.settings(for: guildID) else { return nil }
        try settings.validate(guildID: guildID)
        return settings
    }

    func transaction<Result: Sendable>(
        writing: Bool = true, afterCommit: () -> Void = {}, afterUncertainCommit: () -> Void = {},
        _ operation: () async throws -> Result
    ) async throws -> Result {
        await acquireConnection()
        return try await runTransaction(writing: writing, afterCommit: afterCommit,
                                        afterUncertainCommit: afterUncertainCommit, operation)
    }

    private final class ReadTurn {
        var granted = false
        var continuation: CheckedContinuation<Void, Never>?

        func grant() {
            granted = true
            continuation?.resume()
            continuation = nil
        }
    }

    /// Reserve a place in the same FIFO as writes before returning to the gateway.
    /// The delivery worker awaits the result, so intake need not wait for storage.
    func queueRead<Result: Sendable>(
        _ operation: @escaping @Sendable (isolated GuildStore) async throws -> Result
    ) -> Task<Result, Error> {
        let turn = ReadTurn()
        reserveConnection { turn.grant() }
        return Task {
            await withCheckedContinuation { continuation in
                if turn.granted {
                    continuation.resume()
                } else {
                    turn.continuation = continuation
                }
            }
            return try await runTransaction(writing: false) { try await operation(self) }
        }
    }

    private func runTransaction<Result: Sendable>(
        writing: Bool, afterCommit: () -> Void = {}, afterUncertainCommit: () -> Void = {},
        _ operation: () async throws -> Result
    ) async throws -> Result {
        defer {
            stagedChanges.removeAll(keepingCapacity: true)
            releaseConnection()
        }
        guard !isRetired else { throw StoreError.closed }
        try Task.checkCancellation()
        try await reconcileSyncWithdrawal()
        try await session.database.begin(writing: writing)
        do {
            let result = try await operation()
            try Task.checkCancellation()
            try await session.database.commit()
            afterCommit()
            for change in stagedChanges { syncSession?.append(change) }
            return result
        } catch {
            // The adapters wait for rollback or discard the connection before returning.
            try? await session.database.rollback()
            if writing, case PostgreSQLStoreError.uncertainCommit = error {
                afterUncertainCommit()
                throw StoreError.uncertainWrite
            }
            throw error
        }
    }

    // An actor can run another request at each await. Hold this connection until the whole
    // transaction finishes, including COMMIT or ROLLBACK.
    func acquireConnection() async {
        await withCheckedContinuation { continuation in
            reserveConnection { continuation.resume() }
        }
    }

    private func reserveConnection(_ start: @escaping () -> Void) {
        if inUse {
            waiters.append(start)
        } else {
            inUse = true
            start()
        }
    }

    func releaseConnection() {
        if waiters.isEmpty {
            inUse = false
        } else {
            waiters.removeFirst()()
        }
    }
}

extension GuildStore {
    package func createTally(_ tally: TallyDefinition, for guildID: UInt64) async throws {
        try await transaction {
            _ = try await requireSettings(for: guildID)
            let previous = try await storedTallies(for: guildID)
            _ = try TallyDefinitions(previous.all + [tally])
            try await session.insertTally(tally, for: guildID)
            try await session.restoreDeferredTallyCredits(tally.name, guild: guildID)
            stage(.settings, guild: guildID)
        }
    }

    @discardableResult
    package func updateTally(
        _ name: String, for guildID: UInt64, _ edit: @Sendable (TallyDefinition) throws -> TallyDefinition
    ) async throws -> TallyDefinition {
        try await updateTally(name, for: guildID) { current in
            let updated = try edit(current)
            return (updated, updated)
        }
    }

    package func updateTally<Result: Sendable>(
        _ name: String, for guildID: UInt64, _ edit: @Sendable (TallyDefinition) throws -> (TallyDefinition, Result)
    ) async throws -> Result {
        try await transaction {
            let previous = try await requireTally(name, for: guildID)
            let (updated, result) = try edit(previous)
            guard updated.name == name else { throw StoreError.cannotRenameTally }
            try await session.updateTally(updated, for: guildID)
            if try Self.different(updated, previous) { stage(.settings, guild: guildID) }
            return result
        }
    }

    package func resetTally(_ name: String, for guildID: UInt64) async throws {
        try await transaction {
            _ = try await requireTally(name, for: guildID)
            try await session.resetTally(name, for: guildID)
            try await session.clearPendingTallyCooldowns(name, guild: guildID)
            stage(.counts(name), guild: guildID)
        }
    }

    package func deleteTally(_ name: String, for guildID: UInt64) async throws {
        try await transaction {
            guard try await session.deleteTally(name, for: guildID) else { throw StoreError.unknownTally(name) }
            try await session.clearPendingTallyCooldowns(name, guild: guildID)
            stage(.settings, guild: guildID)
            // A tally recreated before the next send must lose the old counts on peers.
            stage(.counts(name), guild: guildID)
        }
    }

    func requireTally(
        _ name: String, for guildID: UInt64, matchedIn snapshot: TallySnapshot? = nil
    ) async throws -> TallyDefinition {
        guard let tally = try await session.tally(name, for: guildID) else { throw StoreError.unknownTally(name) }
        if let snapshot, snapshot.generations[name] != tally.generation {
            throw StoreError.unknownTally(name)
        }
        return tally.definition
    }

    /// Apply a tally matched against the original message. Cooldown suppresses only the increment.
    @discardableResult
    package func recordMatch(
        _ name: String, for guildID: UInt64, originalAuthorID: UInt64, at timestamp: Date,
        matchedIn snapshot: TallySnapshot? = nil, messageID: UInt64? = nil
    ) async throws -> (count: TallyCount?, reaction: ReactionValue) {
        guard timestamp.timeIntervalSince1970.isFinite, timestamp.timeIntervalSince1970 >= 0 else { throw StoreError.invalidTimestamp }
        guard originalAuthorID != 0 else { throw StoreError.invalidStoredValue }
        return try await transaction {
            let tally = try await requireTally(name, for: guildID, matchedIn: snapshot)
            let update = TallyCountUpdate(
                tally: tally, guildID: guildID, originalAuthorID: originalAuthorID, messageTimestamp: timestamp
            )
            let isSyncing = syncSession?.guild == guildID
            let (previous, lastDisplacedCreditAt) = if isSyncing && tally.cooldownSeconds > 0 {
                try await session.countForCooldown(for: update.key)
            } else {
                (try await session.count(for: update.key), nil as Date?)
            }
            guard var next = try update.countToSave(after: previous, lastDisplacedCreditAt: lastDisplacedCreditAt) else {
                return (nil, update.reaction)
            }
            if let messageID, isSyncing {
                guard try await rememberPendingTallyCredit(update.key, message: messageID, at: timestamp) else {
                    return (nil, update.reaction)
                }
                if let previous, previous.lastCountedAt > timestamp {
                    next = TallyCount(total: next.total, lastCountedAt: previous.lastCountedAt)
                }
                stage(.delta(.count(tally: name, user: originalAuthorID, message: messageID, at: timestamp)), guild: guildID)
            }
            try await session.saveCount(next, for: update.key)
            return (next, update.reaction)
        }
    }

    package func leaderboard(_ name: String, for guildID: UInt64) async throws -> TallyLeaderboard {
        try await transaction(writing: false) {
            let tally = try await requireTally(name, for: guildID)
            let rows = try await session.rankedCounts(name, for: guildID, limit: 10)
            var counts: [TallyCount.Key: TallyCount] = [:]
            for (author, count) in rows {
                let key = TallyCount.Key(guildID: guildID, tallyName: name, originalAuthorID: author)
                counts[key] = count
            }
            return TallyLeaderboard(tally: tally, guildID: guildID, counts: counts)
        }
    }

    package func rankedCandidates(_ name: String, for guildID: UInt64, excluding users: [UInt64] = []) async throws
        -> (tally: TallyDefinition, entries: [(userID: UInt64, count: UInt64)]) {
        try await transaction(writing: false) {
            let tally = try await requireTally(name, for: guildID)
            // Only role lookups consume the extra twenty places allowed by §5.4.
            let counts = try await session.rankedCounts(name, for: guildID, excluding: users, limit: 30)
            return (tally, counts.map { ($0.userID, $0.count.total) })
        }
    }
}
