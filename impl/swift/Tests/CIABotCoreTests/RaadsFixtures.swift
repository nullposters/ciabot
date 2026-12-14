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
        try #require(fixture.cases.count >= 10 && fixture.links.count >= 10)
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
                let options = step.score.map { ["score": $0.option] } ?? [:]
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

    @Test func takeAndSetNameTheRenamedCommand() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "nsa", store: store, raadsURL: "https://raads.example/test")
            let request = try dispatch.definitions.request(guildID: 1, root: "nsa", path: ["raads", "take"])
            let response = try await dispatch.handle(request, caller: 10)
            #expect(response == .reply(
                "Take the RAADS-R at <https://raads.example/test>, then save your total with `/nsa raads set`.", for: request))
            let set = try dispatch.definitions.request(guildID: 1, root: "nsa", path: ["raads", "set"], options: ["score": .integer(10)])
            #expect(try await dispatch.handle(set, caller: 10) == .reply(
                "Saved your RAADS-R score: 10. Anyone in this server can see it with `/nsa raads leaderboard`.", for: set))
        }
    }

    @Test func discordOffersOnlyScoresFrom0To240() throws {
        let definitions = CommandDefinitions()
        let general = try #require(definitions.roots.first)
        let set = try #require(general.routes.first { $0.path == ["raads", "set"] })
        let score = try #require(set.options.first)
        #expect(set.options.count == 1 && score.name == "score" && score.kind == .integer && score.required)
        #expect(score.minValue == 0 && score.maxValue == 240)
        for path in [["raads", "view"], ["raads", "forget"], ["raads", "take"], ["raads", "leaderboard"]] {
            #expect(general.routes.first { $0.path == path }?.options.isEmpty == true)
        }
        for options: [String: CommandValue] in [["user": .user(20)], ["join": .boolean(true)]] {
            #expect(throws: CommandInputError.self) {
                try definitions.request(guildID: 1, root: "cia", path: ["raads", "leaderboard"], options: options)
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

    @Test func leaderboardBreaksTiesAcrossTheFullUserIDRange() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            let dispatch = CommandDispatch(commandName: "nsa", store: store)
            let request = try dispatch.definitions.request(guildID: 1, root: "nsa", path: ["raads", "leaderboard"])
            for (user, score): (UInt64, Int) in [(10, 80), (2, 80), (3, 90), (.max, 80), (.max - 1, 80)] {
                try await store.setRaadsScore(score, for: 1, user: user)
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

    @Test(arguments: [false, true])
    func allExistingScoresAppearAfterUpgrade(fromOptInBoard: Bool) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withSQL { sql in
            _ = try await sql.query("""
                CREATE TABLE raads_scores (
                    guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
                    score INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
                    PRIMARY KEY (guild_id, user_id))
                """)
            _ = try await sql.query("INSERT INTO raads_scores VALUES ('1', '10', 75), ('1', '20', 0), ('2', '10', 42)")
            if fromOptInBoard {
                _ = try await sql.query("""
                    ALTER TABLE raads_scores ADD COLUMN on_leaderboard INTEGER NOT NULL DEFAULT 0
                        CHECK (on_leaderboard IN (0, 1))
                    """)
                _ = try await sql.query("""
                    CREATE INDEX raads_ranking ON raads_scores (guild_id, score DESC, length(user_id), user_id)
                        WHERE on_leaderboard = 1
                    """)
                _ = try await sql.query("UPDATE raads_scores SET on_leaderboard = 1 WHERE user_id = '20'")
            }
        }
        try await database.withStore { (store: GuildStore) async throws in
            #expect(try await store.raadsLeaderboard(for: 1).map(\.user) == [10, 20])
            #expect(try await store.raadsScore(for: 1, user: 10) == 75)
            #expect(try await store.raadsScore(for: 1, user: 20) == 0)
            #expect(try await store.raadsLeaderboard(for: 2).first?.score == 42)
        }
    }

    @Test func scoresSurviveReopeningSettingsImportAndDossierDeletion() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        let now = Date(timeIntervalSince1970: 20_000 * 86_400)
        try await database.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            #expect(try await store.enlist(for: 1, user: 10, at: now, eligible: { _ in true }))
            let settings = try await SettingsFile.export(store: store, guild: 1)
            try await store.setRaadsScore(187, for: 1, user: 10)
            try await store.setRaadsScore(0, for: 1, user: 20)
            #expect(try await SettingsFile.export(store: store, guild: 1) == settings)
            _ = try await SettingsImport(settings).process(store: store, guild: 1, checking: nil, apply: true)
            #expect(try await store.forget(for: 1, user: 10))
        }
        try await database.withStore { (store: GuildStore) async throws in
            #expect(try await store.raadsScore(for: 1, user: 10) == 187)
            #expect(try await store.raadsScore(for: 1, user: 20) == 0)
            #expect(try await store.raadsScore(for: 2, user: 10) == nil)
            #expect(try await store.raadsLeaderboard(for: 1).map(\.user) == [10, 20])
            #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
            #expect(try await store.forgetRaadsScore(for: 1, user: 10))
            #expect(try await !store.forgetRaadsScore(for: 1, user: 10))
            await #expect(throws: GuildStore.StoreError.invalidStoredValue) { try await store.setRaadsScore(241, for: 1, user: 10) }
        }
    }
}
