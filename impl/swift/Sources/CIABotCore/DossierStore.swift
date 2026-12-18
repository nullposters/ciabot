import Foundation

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
}

extension GuildStore {
    static func day(at now: Date) throws -> Int {
        let value = floor(now.timeIntervalSince1970 / 86_400)
        guard let day = Int(exactly: value), day >= Int.min + 89 else { throw StoreError.invalidTimestamp }
        return day
    }

    package func enlistedCount(for guild: UInt64) async throws -> Int {
        try await transaction(writing: false) {
            try await session.enlistedCount(for: guild)
        }
    }

    @discardableResult
    package func enlist(for guild: UInt64, user: UInt64, at now: Date, eligible: @Sendable (GuildSettings) -> Bool) async throws -> Bool {
        try await transaction {
            let settings = try await requireSettings(for: guild)
            guard settings.dossiersEnabled && eligible(settings) else { return false }
            return try await insertPerson(guild: guild, user: user, at: now)
        }
    }

    @discardableResult
    func insertPerson(guild: UInt64, user: UInt64, at now: Date) async throws -> Bool {
        guard now.timeIntervalSince1970.isFinite, now.timeIntervalSince1970 >= 0, user != 0 else { throw StoreError.invalidStoredValue }
        return try await session.insertPerson(.init(guild: guild, user: user, generation: UUID().uuidString, enlistedAt: now))
    }

    @discardableResult
    package func forget(for guild: UInt64, user: UInt64) async throws -> Bool {
        try await transaction { try await deletePerson(guild: guild, user: user) }
    }

    @discardableResult
    func deletePerson(guild: UInt64, user: UInt64) async throws -> Bool {
        try await session.deletePerson(guild: guild, user: user)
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
                                 channels: settings.channels)
        }
    }

    func storedPerson(guild: UInt64, user: UInt64) async throws -> DossierEnlistment? {
        try await session.person(guild: guild, user: user)
    }

    func days(guild: UInt64, user: UInt64, from: Int, through: Int) async throws -> [Int: DossierTotals] {
        let days = try await session.days(guild: guild, user: user, from: from, through: through)
        for totals in days.values { try totals.validate() }
        return days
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
            try await session.topTally(for: guild, user: user)
        }
    }

    func saveDay(guild: UInt64, user: UInt64, day: Int, totals: DossierTotals) async throws {
        guard day >= 0 else { throw StoreError.invalidTimestamp }
        try totals.validate()
        try await session.saveDay(guild: guild, user: user, day: day, totals: totals)
    }

    @discardableResult
    package func recordDossier(_ token: DossierEnlistment, at timestamp: Date, channel: UInt64, replyAuthor: UInt64?,
                               redacted: Bool, scored: Bool, interest: String?, eligible: @Sendable (GuildSettings) -> Bool) async throws -> Bool {
        try await transaction {
            let settings = try await requireSettings(for: token.guild)
            guard settings.dossiersEnabled, eligible(settings),
                  try await storedPerson(guild: token.guild, user: token.user) == token else { return false }
            let day = try Self.day(at: timestamp)
            let seconds = timestamp.timeIntervalSince1970.truncatingRemainder(dividingBy: 86_400)
            let hour = Int((seconds < 0 ? seconds + 86_400 : seconds) / 3600)
            var totals = try await days(guild: token.guild, user: token.user, from: day, through: day)[day] ?? .init()
            func increment(_ count: inout Int) throws {
                guard count >= 0 && count < Int.max else { throw StoreError.invalidStoredValue }
                count += 1
            }
            guard totals.hours.count == 24, channel != 0 else { throw StoreError.invalidStoredValue }
            try increment(&totals.messages)
            try increment(&totals.hours[hour])
            try increment(&totals.channels[String(channel), default: 0])
            if let replyAuthor, replyAuthor != token.user && replyAuthor != 0 {
                try increment(&totals.replies[String(replyAuthor), default: 0])
            }
            if redacted { try increment(&totals.redactions) }
            if scored {
                try increment(&totals.scored)
                if let interest { try increment(&totals.interests.counts[Data(interest.utf8), default: 0]) }
            }
            try await saveDay(guild: token.guild, user: token.user, day: day, totals: totals)
            return true
        }
    }

    package func pruneDossiers(now: Date) async throws {
        try await transaction {
            let oldest = try Self.day(at: now) - 89
            try await session.pruneDays(before: oldest)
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
