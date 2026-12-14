import Foundation
import SQLiteNIO
import Testing

@testable import CIABotCore

private struct RaadsFixture: Decodable {
    /// A raw option as Discord could send it, or as the shared cases pass it when Discord would refuse it.
    enum Score: Decodable {
        case integer(Int), number(Double), string(String)

        init(from decoder: any Decoder) throws {
            let value = try decoder.singleValueContainer()
            if let integer = try? value.decode(Int.self) { self = .integer(integer) }
            else if let number = try? value.decode(Double.self) { self = .number(number) }
            else { self = .string(try value.decode(String.self)) }
        }

        var option: CommandValue {
            switch self {
            case .integer(let value): .integer(value)
            case .number(let value): .number(value)
            case .string(let value): .string(value)
            }
        }
    }
    struct Step: Decodable {
        let server, user, command, want: String
        let score: Score?
        let join: Bool?
        let ephemeral: Bool
    }
    struct Case: Decodable, CustomTestStringConvertible {
        let name: String
        let link: String?
        let steps: [Step]
        var testDescription: String { name }
    }
    struct Link: Decodable, CustomTestStringConvertible {
        let name, value: String
        let want: String?
        let invalid: Bool?
        var testDescription: String { name }
    }

    let cases: [Case]
    let links: [Link]

    static func load() throws -> Self {
        let fixture = try SharedFixtures.load("raads.json", as: Self.self)
        try #require(fixture.cases.count >= 5 && fixture.links.count >= 8)
        return fixture
    }
}

@Suite private struct RaadsFixtures {
    @Test(arguments: try RaadsFixture.load().cases)
    func cases(_ fixture: RaadsFixture.Case) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "cia", store: store, raadsURL: fixture.link ?? "")
            for (index, step) in fixture.steps.enumerated() {
                let guild = try #require(UInt64(step.server))
                let user = try #require(UInt64(step.user))
                var options = step.score.map { ["score": $0.option] } ?? [:]
                if let join = step.join { options["join"] = .boolean(join) }
                let response: CommandResponse
                do {
                    let request = try dispatch.definitions.request(guildID: guild, root: "cia", path: ["raads", step.command], options: options)
                    response = try await dispatch.handle(request, caller: user)
                } catch let error as CommandInputError {
                    // The adapter answers a refused request the same way.
                    response = .failure(error.description)
                }
                guard case .message(let message) = response else {
                    Issue.record("Step \(index): expected a message"); return
                }
                #expect(message.content == step.want, "Step \(index)")
                #expect(message.ephemeral == step.ephemeral && !message.mentionsAllowed, "Step \(index)")
            }
        }
    }

    @Test(arguments: try RaadsFixture.load().links)
    func links(_ fixture: RaadsFixture.Link) throws {
        if fixture.invalid == true {
            #expect(RaadsCommands.link(fixture.value) == nil)
            #expect(throws: StartupSettings.ValidationError.self) {
                try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_RAADS_URL": fixture.value])
            }
        } else {
            let want = try #require(fixture.want)
            #expect(RaadsCommands.link(fixture.value) == want)
            let settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_RAADS_URL": fixture.value])
            #expect(settings.raadsURL == want)
        }
    }
}

@Suite private struct RaadsCommandTests {
    @Test func unsetLink() throws {
        #expect(try StartupSettings(environment: ["DISCORD_TOKEN": "dummy"]).raadsURL == "")
    }

    @Test func takeNamesTheRenamedCommand() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "nsa", store: store, raadsURL: "https://raads.example/test")
            let request = try dispatch.definitions.request(guildID: 1, root: "nsa", path: ["raads", "take"])
            let response = try await dispatch.handle(request, caller: 10)
            #expect(response == .reply(
                "Take the RAADS-R at <https://raads.example/test>, then save your total with `/nsa raads set`.", for: request))
        }
    }

    @Test func discordOffersOnlyScoresFrom0To240() throws {
        let definitions = CommandDefinitions()
        let general = try #require(definitions.roots.first)
        let set = try #require(general.routes.first { $0.path == ["raads", "set"] })
        let score = try #require(set.options.first)
        #expect(set.options.count == 1 && score.name == "score" && score.kind == .integer && score.required)
        #expect(score.minValue == 0 && score.maxValue == 240)
        // The only way to share is to join with your own score.
        for path in [["raads", "view"], ["raads", "forget"], ["raads", "take"]] {
            #expect(general.routes.first { $0.path == path }?.options.isEmpty == true)
        }
        let board = try #require(general.routes.first { $0.path == ["raads", "leaderboard"] })
        let join = try #require(board.options.first)
        #expect(board.options.count == 1 && join.name == "join" && join.kind == .boolean && !join.required)
        #expect(join.description.contains("anyone in this server see your name and current score"))
        for options: [String: CommandValue] in [["user": .user(20)], ["join": .string("true")]] {
            #expect(throws: CommandInputError.self) {
                try definitions.request(guildID: 1, root: "cia", path: board.path, options: options)
            }
        }
    }

    @Test func aCallerIsRequired() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "cia", store: store)
            let request = try dispatch.definitions.request(guildID: 1, root: "cia", path: ["raads", "view"])
            guard case .message(let message) = try await dispatch.handle(request) else { Issue.record("Expected a message"); return }
            #expect(message.ephemeral && !message.content.contains("score:"))
        }
    }

    @Test func consentFollowsOnlyTheCurrentScoreInOneServer() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "cia", store: store)
            func run(_ command: String, guild: UInt64 = 1, score: Int? = nil, join: Bool? = nil) async throws -> String {
                var options: [String: CommandValue] = [:]
                if let score { options["score"] = .integer(score) }
                if let join { options["join"] = .boolean(join) }
                let request = try dispatch.definitions.request(guildID: guild, root: "cia", path: ["raads", command], options: options)
                guard case .message(let reply) = try await dispatch.handle(request, caller: 10) else {
                    Issue.record("Expected a private reply"); return ""
                }
                #expect(reply.ephemeral && !reply.mentionsAllowed)
                return reply.content
            }
            let empty = "Nobody has joined this server's RAADS-R leaderboard yet."
            let joined = "You joined this server's RAADS-R leaderboard."
            #expect(try await run("leaderboard", join: true) == "No RAADS-R score saved in this server.")
            #expect(try await run("leaderboard", join: false) == "You left this server's RAADS-R leaderboard.")
            _ = try await run("set", score: 75)
            #expect(try await run("leaderboard") == empty)
            #expect(try await run("leaderboard", join: true) == joined)
            #expect(try await run("leaderboard", join: true) == joined)
            await #expect(throws: CommandInputError.self) { try await run("set", score: 241) }
            _ = try await run("view")
            _ = try await run("take")
            #expect(try await run("leaderboard") == "RAADS-R leaderboard\n1. <@10> — 75")

            _ = try await run("set", guild: 2, score: 91)
            #expect(try await run("leaderboard", guild: 2) == empty)
            _ = try await run("leaderboard", guild: 2, join: true)
            for score in [75, 80] {
                _ = try await run("set", score: score)
                #expect(try await run("leaderboard") == empty)
                _ = try await run("leaderboard", join: true)
            }
            _ = try await run("forget")
            #expect(try await run("leaderboard") == empty)
            _ = try await run("set", score: 50)
            #expect(try await run("leaderboard") == empty)
            #expect(try await run("leaderboard", guild: 2) == "RAADS-R leaderboard\n1. <@10> — 91")
        }
    }

    @Test func leaderboardRanksOnlySharedScoresAndBreaksTiesByNumericID() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "nsa", store: store)
            let request = try dispatch.definitions.request(guildID: 1, root: "nsa", path: ["raads", "leaderboard"])
            try await store.setRaadsScore(240, for: 1, user: 4)
            for (user, score): (UInt64, Int) in [(10, 80), (2, 80), (3, 90), (.max, 80), (.max - 1, 80)] {
                try await store.setRaadsScore(score, for: 1, user: user)
                #expect(try await store.setRaadsParticipation(true, for: 1, user: user))
            }
            let expected = """
                RAADS-R leaderboard
                1. <@3> — 90
                2. <@2> — 80
                3. <@10> — 80
                4. <@\(UInt64.max - 1)> — 80
                5. <@\(UInt64.max)> — 80
                """
            #expect(try await dispatch.handle(request, caller: 4) == .reply(expected, for: request))
            #expect(try await dispatch.handle(request, caller: 42) == .reply(expected, for: request))
        }
    }

    @Test func leavingPromotesTheNextMemberIntoTheTopTen() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            for user in (1...11).reversed() {
                try await store.setRaadsScore(50, for: 1, user: UInt64(user))
                #expect(try await store.setRaadsParticipation(true, for: 1, user: UInt64(user)))
            }
            #expect(try await store.raadsLeaderboard(for: 1).map(\.user) == Array(UInt64(1)...10))
            #expect(try await store.setRaadsParticipation(false, for: 1, user: 1))
            #expect(try await store.raadsLeaderboard(for: 1).map(\.user) == Array(UInt64(2)...11))
        }
    }

    @Test func existingScoresStartPrivateAfterUpgrade() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withSQL { sql in
            _ = try await sql.query("""
                CREATE TABLE raads_scores (
                    guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
                    score INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
                    PRIMARY KEY (guild_id, user_id))
                """)
            _ = try await sql.query("INSERT INTO raads_scores VALUES ('1', '10', 75)")
        }
        try await database.withStore { (store: GuildStore) async throws in
            #expect(try await store.raadsScore(for: 1, user: 10) == 75)
            #expect(try await store.raadsLeaderboard(for: 1).isEmpty)
            #expect(try await store.setRaadsParticipation(true, for: 1, user: 10))
            #expect(try await store.raadsLeaderboard(for: 1).first?.score == 75)
        }
    }

    @Test func scoresAndConsentSurviveReopeningAndStayOutOfTransfers() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        let now = Date(timeIntervalSince1970: 20_000 * 86_400)
        try await database.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            #expect(try await store.enlist(for: 1, user: 10, at: now, eligible: { _ in true }))
            let before = try await SettingsFile.exportWithData(store: store, guild: 1, includeDossiers: true, now: now)
            try await store.setRaadsScore(187, for: 1, user: 10)
            try await store.setRaadsScore(0, for: 1, user: 20)
            #expect(try await store.setRaadsParticipation(true, for: 1, user: 10))
            // Exports are byte for byte the same with private and shared scores.
            let after = try await SettingsFile.exportWithData(store: store, guild: 1, includeDossiers: true, now: now)
            #expect(after.settings == before.settings && after.data == before.data)
            // Importing settings and data leaves scores alone.
            _ = try await SettingsImport(before.settings).process(store: store, guild: 1, checking: nil, apply: true)
            _ = try await store.importActivity(ActivityDataFile.decode(before.data), for: 1, now: now, apply: true)
            // Leaving dossiers leaves the score too.
            #expect(try await store.forget(for: 1, user: 10))
        }
        try await database.withStore { (store: GuildStore) async throws in
            #expect(try await store.raadsScore(for: 1, user: 10) == 187)
            #expect(try await store.raadsScore(for: 1, user: 20) == 0)
            #expect(try await store.raadsScore(for: 2, user: 10) == nil)
            #expect(try await store.raadsLeaderboard(for: 1).map(\.user) == [10])
            #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
            #expect(try await store.forgetRaadsScore(for: 1, user: 10))
            #expect(try await !store.forgetRaadsScore(for: 1, user: 10))
            await #expect(throws: GuildStore.StoreError.invalidStoredValue) { try await store.setRaadsScore(241, for: 1, user: 10) }
        }
    }
}
