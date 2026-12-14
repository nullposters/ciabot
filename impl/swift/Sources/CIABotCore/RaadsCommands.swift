import Foundation
import SQLiteNIO

/// Scores are private by default. Only the opt-in board can show another member's score (§12.1).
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
            return .reply("Saved your RAADS-R score: \(score).", for: request)
        case ["raads", "view"]:
            guard let score = try await store.raadsScore(for: guild, user: try requireCaller(caller)) else {
                return .reply(noneSaved, for: request)
            }
            return .reply("Your RAADS-R score: \(score).", for: request)
        case ["raads", "forget"]:
            let deleted = try await store.forgetRaadsScore(for: guild, user: try requireCaller(caller))
            return .reply(deleted ? "Deleted your RAADS-R score." : noneSaved, for: request)
        case ["raads", "leaderboard"]:
            let user = try requireCaller(caller)
            if let join = request.boolean("join") {
                let hasScore = try await store.setRaadsParticipation(join, for: guild, user: user)
                if join && !hasScore { return .reply(noneSaved, for: request) }
                return .reply(join ? "You joined this server's RAADS-R leaderboard."
                                   : "You left this server's RAADS-R leaderboard.", for: request)
            }
            let entries = try await store.raadsLeaderboard(for: guild)
            guard !entries.isEmpty else {
                return .reply("Nobody has joined this server's RAADS-R leaderboard yet.", for: request)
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
    /// Not tied to the guilds table, so nothing done to a server's settings or data reaches it.
    func createRaadsTable() async throws {
        _ = try await database.query("""
            CREATE TABLE IF NOT EXISTS raads_scores (
                guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
                score INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
                PRIMARY KEY (guild_id, user_id))
            """)
        // New and pre-leaderboard databases both start with every score private.
        let columns = try await database.query("PRAGMA table_info(raads_scores)")
        if !columns.contains(where: { $0.column("name")?.string == "on_leaderboard" }) {
            _ = try await database.query("""
                ALTER TABLE raads_scores ADD COLUMN on_leaderboard INTEGER NOT NULL DEFAULT 0
                    CHECK (on_leaderboard IN (0, 1))
                """)
        }
        _ = try await database.query("""
            CREATE INDEX IF NOT EXISTS raads_ranking
                ON raads_scores (guild_id, score DESC, length(user_id), user_id)
                WHERE on_leaderboard = 1
            """)
    }

    package func raadsScore(for guild: UInt64, user: UInt64) async throws -> Int? {
        try await transaction(writing: false) {
            let rows = try await database.query("SELECT score FROM raads_scores WHERE guild_id = ? AND user_id = ?",
                                                [.text(String(guild)), .text(String(user))])
            guard let row = rows.first else { return nil }
            guard let score = row.column("score")?.integer, RaadsCommands.scores.contains(score) else {
                throw StoreError.invalidStoredValue
            }
            return score
        }
    }

    package func setRaadsScore(_ score: Int, for guild: UInt64, user: UInt64) async throws {
        guard RaadsCommands.scores.contains(score) else { throw StoreError.invalidStoredValue }
        try await transaction {
            _ = try await database.query("""
                INSERT INTO raads_scores (guild_id, user_id, score) VALUES (?, ?, ?)
                ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score, on_leaderboard = 0
                """, [.text(String(guild)), .text(String(user)), .integer(score)])
        }
    }

    /// Returns whether the caller has a score, even if participation was already as requested.
    func setRaadsParticipation(_ joined: Bool, for guild: UInt64, user: UInt64) async throws -> Bool {
        try await transaction {
            let rows = try await database.query("""
                UPDATE raads_scores SET on_leaderboard = ? WHERE guild_id = ? AND user_id = ?
                RETURNING user_id
                """, [.integer(joined ? 1 : 0), .text(String(guild)), .text(String(user))])
            return !rows.isEmpty
        }
    }

    func raadsLeaderboard(for guild: UInt64) async throws -> [(user: UInt64, score: Int)] {
        try await transaction(writing: false) {
            // Snowflakes use unsigned decimal text. Sort by length then digits to avoid signed overflow.
            let rows = try await database.query("""
                SELECT user_id, score FROM raads_scores WHERE guild_id = ? AND on_leaderboard = 1
                ORDER BY score DESC, length(user_id), user_id LIMIT 10
                """, [.text(String(guild))])
            return try rows.map { row in
                guard case .text(let raw) = row.column("user_id"), let user = UInt64(raw), user > 0, String(user) == raw,
                      let score = row.column("score")?.integer, RaadsCommands.scores.contains(score) else {
                    throw StoreError.invalidStoredValue
                }
                return (user, score)
            }
        }
    }

    @discardableResult
    package func forgetRaadsScore(for guild: UInt64, user: UInt64) async throws -> Bool {
        try await transaction {
            let rows = try await database.query("DELETE FROM raads_scores WHERE guild_id = ? AND user_id = ? RETURNING user_id",
                                                [.text(String(guild)), .text(String(user))])
            return !rows.isEmpty
        }
    }
}
