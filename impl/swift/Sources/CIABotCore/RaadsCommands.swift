import Foundation
import SQLiteNIO

/// The private RAADS-R tracker (spec §12). The bot asks no questionnaire questions and offers no
/// interpretation. `take` links to a page elsewhere set with CIABOT_RAADS_URL. Scores stay out of
/// logs, dossiers, leaderboards, exports and imports, and only the caller's own score is reachable.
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
                ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score
                """, [.text(String(guild)), .text(String(user)), .integer(score)])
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
