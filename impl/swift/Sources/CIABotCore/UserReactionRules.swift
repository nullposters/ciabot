package struct UserReactionRule: Sendable {
    package enum ValidationError: Error, Equatable {
        case zeroUserID
        case invalidChance
    }

    package let userID: UInt64
    package let reaction: ReactionValue
    package let chance: Int

    package init(userID: UInt64, reaction: String, chance: Int) throws {
        guard userID != 0 else { throw ValidationError.zeroUserID }
        guard (1 ... 100).contains(chance) else { throw ValidationError.invalidChance }
        self.userID = userID
        self.reaction = try ReactionValue(reaction)
        self.chance = chance
    }
}

/// A server's validated user-reaction rules in configuration order.
package struct UserReactionRules: Sendable {
    package enum ValidationError: Error, Equatable {
        case tooManyRules
        case duplicateReaction(userID: UInt64, reaction: String)
    }

    package static let defaults = try! Self([])
    package let all: [UserReactionRule]

    package init(_ rules: [UserReactionRule]) throws(ValidationError) {
        guard rules.count <= 25 else { throw .tooManyRules }
        // Compare the trimmed spelling exactly, including canonically equivalent Unicode forms.
        var spellingsByUser: [UInt64: Set<[UInt8]>] = [:]
        for rule in rules {
            let stored = rule.reaction.stored
            guard spellingsByUser[rule.userID, default: []].insert(Array(stored.utf8)).inserted else {
                throw .duplicateReaction(userID: rule.userID, reaction: stored)
            }
        }
        all = rules
    }

    package func selected(for authorID: UInt64) -> [ReactionValue] {
        selected(for: authorID) { Int.random(in: 0 ..< $0) }
    }

    /// The draw receives 100 and returns an integer in 0 ..< 100 for each matching rule.
    package func selected(
        for authorID: UInt64, tallies: [ReactionValue] = [], draw: (_ upperBound: Int) throws -> Int
    ) rethrows -> [ReactionValue] {
        var selected: [ReactionValue] = []
        var hasSpelling = tallies.contains(where: \.isSpelling)
        for rule in all where rule.userID == authorID {
            guard try draw(100) < rule.chance else { continue }
            if rule.reaction.isSpelling {
                guard !hasSpelling else { continue }
                hasSpelling = true
            }
            selected.append(rule.reaction)
        }
        return selected
    }
}
