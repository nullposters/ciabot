import Foundation
import SQLiteNIO

/// RAADS-R replies are ephemeral. Anyone in the guild can read its leaderboard (§12.1).
package enum RaadsCommands {
    package static let scores = 0...240
    package static let invalid = "Enter a whole number from 0 to 240."
    static let noneSaved = "No RAADS-R score saved in this server."
    static let noLink = "This bot has no RAADS-R link set up."
    static let maxLinkLength = 500

    /// Reads CIABOT_RAADS_URL: "" for no link, nil when the value is invalid.
    package static func link(_ raw: String) -> String? {
        let link = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if link.isEmpty { return "" }
        let scalars = link.unicodeScalars
        let scheme = "https://"
        // Compared by scalars: a combining mark after the scheme still leaves it a scheme.
        guard scalars.count > scheme.unicodeScalars.count, scalars.count <= maxLinkLength,
              Array(link.lowercased().unicodeScalars.prefix(scheme.unicodeScalars.count)) == Array(scheme.unicodeScalars),
              !scalars.contains(where: { $0.properties.isWhitespace || $0 == "<" || $0 == ">" }) else { return nil }
        return link
    }

    static func handle(_ request: CommandRequest, caller: UInt64?, store: GuildStore, link: String) async throws -> CommandResponse {
        let guild = request.guildID
        switch request.path {
        case ["raads", "take"]:
            let text = link.isEmpty ? noLink
                : "Take the RAADS-R at <\(link)>, then save your total with `/\(request.commandName) raads set`."
            return .reply(text, for: request)
        case ["raads", "set"]:
            guard let score = request.integer("score"), scores.contains(score) else { throw CommandInputError(invalid) }
            try await store.setRaadsScore(score, for: guild, user: try requireCaller(caller))
            return .reply("Saved your RAADS-R score: \(score). Anyone in this server can see it with `/\(request.commandName) raads leaderboard`.", for: request)
        case ["raads", "view"]:
            guard let score = try await store.raadsScore(for: guild, user: try requireCaller(caller)) else {
                return .reply(noneSaved, for: request)
            }
            return .reply("Your RAADS-R score: \(score).", for: request)
        case ["raads", "forget"]:
            let deleted = try await store.forgetRaadsScore(for: guild, user: try requireCaller(caller))
            return .reply(deleted ? "Deleted your RAADS-R score." : noneSaved, for: request)
        case ["raads", "leaderboard"]:
            let entries = try await store.raadsLeaderboard(for: guild)
            guard !entries.isEmpty else {
                return .reply("Nobody has saved a RAADS-R score in this server yet.", for: request)
            }
            var text = "RAADS-R leaderboard"
            for (index, entry) in entries.enumerated() {
                text += "\n\(index + 1). <@\(entry.user)> — \(entry.score)"
            }
            return .reply(text, for: request)
        default:
            throw CommandInputError("Unknown command.")
        }
    }

    private static func requireCaller(_ caller: UInt64?) throws -> UInt64 {
        guard let caller, caller != 0 else { throw CommandInputError("Could not identify you. Please try again.") }
        return caller
    }
}

extension GuildStore {
    func createRaadsTable() async throws {
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS raads_scores (
                guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
                score INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
                PRIMARY KEY (guild_id, user_id))
            """)
        // Upgrade the opt-in board and its partial index, preserving each member's score.
        let columns = try await database.query("PRAGMA table_info(raads_scores)")
        if columns.contains(where: { $0.column("name")?.string == "on_leaderboard" }) {
            _ = try await database.query("DROP INDEX IF EXISTS raads_ranking")
            _ = try await database.query("ALTER TABLE raads_scores DROP COLUMN on_leaderboard")
        }
        _ = try await database.query("""
            CREATE INDEX IF NOT EXISTS raads_ranking
                ON raads_scores (guild_id, score DESC, length(user_id), user_id)
            """)
    }

    package func raadsScore(for guild: UInt64, user: UInt64) async throws -> Int? {
        try await transaction(writing: false) {
            try await storedRaadsScore(for: guild, user: user)
        }
    }

    package func setRaadsScore(_ score: Int, for guild: UInt64, user: UInt64) async throws {
        try await transaction {
            try await saveRaadsScore(score, for: guild, user: user)
            stage(.raads(user), guild: guild)
        }
    }

    func storedRaadsScore(for guild: UInt64, user: UInt64) async throws -> Int? {
        let rows = try await database.query("SELECT score FROM raads_scores WHERE guild_id = ? AND user_id = ?",
                                            [.text(String(guild)), .text(String(user))])
        return try rows.first.map(Self.raadsScore(from:))
    }

    func saveRaadsScore(_ score: Int, for guild: UInt64, user: UInt64) async throws {
        guard user > 0, RaadsCommands.scores.contains(score) else { throw StoreError.invalidStoredValue }
        _ = try await database.query("""
            INSERT INTO raads_scores (guild_id, user_id, score) VALUES (?, ?, ?)
            ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score
            """, [.text(String(guild)), .text(String(user)), .integer(score)])
    }

    func storedRaadsScores(for guild: UInt64) async throws -> [UInt64: Int] {
        let entries = try await rankedRaadsScores(for: guild, limit: -1)
        return Dictionary(uniqueKeysWithValues: entries)
    }

    func raadsLeaderboard(for guild: UInt64) async throws -> [(user: UInt64, score: Int)] {
        try await transaction(writing: false) {
            try await rankedRaadsScores(for: guild, limit: 10)
        }
    }

    private func rankedRaadsScores(for guild: UInt64, limit: Int) async throws -> [(user: UInt64, score: Int)] {
        // Snowflakes use unsigned decimal text. Sort by length then digits to avoid signed overflow.
        let rows = try await database.query("""
            SELECT user_id, score FROM raads_scores WHERE guild_id = ?
            ORDER BY score DESC, length(user_id), user_id LIMIT ?
            """, [.text(String(guild)), .integer(limit)])
        return try rows.map { row in
            guard case .text(let raw) = row.column("user_id"), let user = UInt64(raw), user > 0, String(user) == raw else {
                throw StoreError.invalidStoredValue
            }
            return (user, try Self.raadsScore(from: row))
        }
    }

    private static func raadsScore(from row: SQLiteRow) throws -> Int {
        guard case .integer(let score) = row.column("score"), RaadsCommands.scores.contains(score) else {
            throw StoreError.invalidStoredValue
        }
        return score
    }

    @discardableResult
    package func forgetRaadsScore(for guild: UInt64, user: UInt64) async throws -> Bool {
        try await transaction {
            let deleted = try await deleteRaadsScore(for: guild, user: user)
            if deleted { stage(.raads(user), guild: guild) }
            return deleted
        }
    }

    @discardableResult
    func deleteRaadsScore(for guild: UInt64, user: UInt64) async throws -> Bool {
        let rows = try await database.query("DELETE FROM raads_scores WHERE guild_id = ? AND user_id = ? RETURNING user_id",
                                                [.text(String(guild)), .text(String(user))])
        return !rows.isEmpty
    }
}
