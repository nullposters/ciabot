import Foundation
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
        // Nobody else's score is reachable: no target member and no sharing.
        for path in [["raads", "view"], ["raads", "forget"], ["raads", "take"]] {
            #expect(general.routes.first { $0.path == path }?.options.isEmpty == true)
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

    @Test func scoresSurviveReopeningAndStayOutOfEverythingElse() async throws {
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
            // Exports are byte for byte the same with scores saved.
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
            #expect(try await store.forgetRaadsScore(for: 1, user: 10))
            #expect(try await !store.forgetRaadsScore(for: 1, user: 10))
            await #expect(throws: GuildStore.StoreError.invalidStoredValue) { try await store.setRaadsScore(241, for: 1, user: 10) }
        }
    }
}
