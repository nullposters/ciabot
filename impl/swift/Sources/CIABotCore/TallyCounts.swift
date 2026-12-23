import Foundation

package struct TallyCount: Equatable, Sendable {
    package struct Key: Hashable, Sendable {
        package let guildID: UInt64
        package let tallyName: String
        package let originalAuthorID: UInt64

        package init(guildID: UInt64, tallyName: String, originalAuthorID: UInt64) {
            self.guildID = guildID
            self.tallyName = tallyName
            self.originalAuthorID = originalAuthorID
        }
    }

    package let total: UInt64
    package let lastCountedAt: Date

    package init(total: UInt64, lastCountedAt: Date) {
        self.total = total
        self.lastCountedAt = lastCountedAt
    }
}

/// One tally matched against the original Discord message, before any replay.
package struct TallyCountUpdate: Sendable {
    package enum CountError: Error {
        case overflow
    }

    package let key: TallyCount.Key
    package let reaction: ReactionValue
    private let cooldownSeconds: Int
    private let messageTimestamp: Date

    package init(tally: TallyDefinition, guildID: UInt64, originalAuthorID: UInt64, messageTimestamp: Date) {
        key = TallyCount.Key(guildID: guildID, tallyName: tally.name, originalAuthorID: originalAuthorID)
        reaction = tally.reaction
        cooldownSeconds = tally.cooldownSeconds
        self.messageTimestamp = messageTimestamp
    }

    /// Read the previous value for `key` and save the result in the same transaction.
    /// A nil result leaves the stored value untouched. The match still carries its reaction.
    package func countToSave(after previous: TallyCount?, lastDisplacedCreditAt: Date? = nil) throws(CountError) -> TallyCount? {
        if cooldownSeconds > 0 {
            if let previous, previous.total > 0,
               messageTimestamp < previous.lastCountedAt.addingTimeInterval(TimeInterval(cooldownSeconds)) { return nil }
            if let lastDisplacedCreditAt,
               messageTimestamp < lastDisplacedCreditAt.addingTimeInterval(TimeInterval(cooldownSeconds)) { return nil }
        }
        let total = previous?.total ?? 0
        guard total < .max else { throw .overflow }
        return TallyCount(total: total + 1, lastCountedAt: messageTimestamp)
    }
}

package struct TallyLeaderboard: Sendable {
    package let header: String
    package let entries: [(userID: UInt64, count: UInt64)]

    package init(tally: TallyDefinition, guildID: UInt64, counts: [TallyCount.Key: TallyCount]) {
        let standings = counts.filter { key, count in
            key.guildID == guildID && key.tallyName == tally.name && count.total > 0
        }.sorted { first, second in
            if first.value.total != second.value.total { return first.value.total > second.value.total }
            if first.value.lastCountedAt != second.value.lastCountedAt {
                return first.value.lastCountedAt < second.value.lastCountedAt
            }
            return first.key.originalAuthorID < second.key.originalAuthorID
        }
        self.init(tally: tally, entries: standings.prefix(10).map { ($0.key.originalAuthorID, $0.value.total) })
    }

    package init(tally: TallyDefinition, entries: [(userID: UInt64, count: UInt64)]) {
        let literalName = tally.name.replacingOccurrences(of: "_", with: "\\_").replacingOccurrences(of: "-", with: "\\-")
        header = tally.header.isEmpty ? "\(literalName) leaderboard" : tally.header
        self.entries = entries
    }

    /// Send as a public reply with allowed mentions disabled, including mentions in the header.
    package var content: String {
        guard !entries.isEmpty else { return header + "\nNobody yet." }
        let rows = entries.enumerated().map { index, entry in
            "\(index + 1). <@\(entry.userID)> · \(entry.count)"
        }
        return ([header] + rows).joined(separator: "\n")
    }
}
