import Foundation
import Testing
import TOMLDecoder

@testable import CIABotCore

enum PortableSettingsValue: Decodable, Equatable, Sendable {
    case integer(Int64), string(String), boolean(Bool)
    case list([PortableSettingsValue]), table([String: PortableSettingsValue])

    init(from decoder: Decoder) throws {
        let field = try decoder.singleValueContainer()
        if let flag = try? field.decode(Bool.self) { self = .boolean(flag) }
        else if let value = try? field.decode(Int64.self) { self = .integer(value) }
        else if let text = try? field.decode(String.self) { self = .string(text) }
        else if let list = try? field.decode([Self].self) { self = .list(list) }
        else { self = .table(try field.decode([String: Self].self)) }
    }

    static func decode(_ data: Data) throws -> [String: Self] {
        let table = try TOMLTable(source: data)
        let parsed = try Dictionary<String, Any>(table)
        let bytes = try JSONSerialization.data(withJSONObject: parsed)
        return try JSONDecoder().decode([String: Self].self, from: bytes)
    }
}

struct SettingsFileCase: Decodable, Sendable, CustomTestStringConvertible {
    private struct Expected: Decodable, Sendable {
        let settings: [String: PortableSettingsValue]?
        let tallies: PortableSettingsValue?
        let ignored: [String]
    }
    private let name, file: String
    private let invalid: Bool?
    private let want: Expected?
    var testDescription: String { name }

    static func cases() throws -> [Self] {
        struct Topics: Decodable { let settings_files: [SettingsFileCase] }
        let ordinary = try SharedFixtures.cases("settings_file.json", as: Self.self)
        let topics = try SharedFixtures.load("topics.json", as: Topics.self).settings_files
        try #require(ordinary.count >= 35 && topics.count >= 6)
        return ordinary + topics
    }

    func verify(_ contract: StoreContract) async throws {
        let guild: UInt64 = 999
        let saved = try await contract.withStore { store in
            try await store.observe(guild)
            let before = try await SettingsFile.export(store: store, guild: guild)
            let result: SettingsImport.Result
            do {
                let input = try SettingsImport(Data(file.utf8))
                result = try await input.process(store: store, guild: guild, checking: nil, apply: true)
            } catch let error as TransferError {
                #expect(invalid == true, "\(error)")
                #expect(try await SettingsFile.export(store: store, guild: guild) == before)
                return try PortableSettingsValue.decode(before)
            }
            let want = try #require(self.want)
            let exported = try await SettingsFile.export(store: store, guild: guild)
            let actual = try PortableSettingsValue.decode(exported)
            #expect(actual["format"] == .integer(1))
            for (key, expected) in want.settings ?? [:] { #expect(actual[key] == expected, "Field \(key)") }
            if let expected = want.tallies { #expect(actual["tallies"] == expected) }
            #expect(result.ignored == want.ignored.sorted())
            return actual
        }
        try await contract.withStore { reopened in
            let persisted = try await SettingsFile.export(store: reopened, guild: guild)
            #expect(try PortableSettingsValue.decode(persisted) == saved)
        }
    }
}

@Suite struct SettingsFileTests {
    @Test func trackingModeTransfer() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            try await store.observe(1)
            let clean = try await SettingsFile.export(store: store, guild: 1)
            #expect(try TOMLTable(source: clean).string(forKey: "tracking_mode") == "clean")
            let edit = try SettingsImport(Data("format = 1\ntracking_mode = \"fake\"".utf8))
            let preview = try await edit.process(store: store, guild: 1, checking: nil, apply: false)
            #expect(preview.changes == ["tracking_mode → \"fake\""])
            #expect(try await store.settings(for: 1).trackingMode == .clean)
            _ = try await edit.process(store: store, guild: 1, checking: nil, apply: true)
            let oldFile = try SettingsImport(Data("format = 1".utf8))
            _ = try await oldFile.process(store: store, guild: 1, checking: nil, apply: true)
            let fake = try await SettingsFile.export(store: store, guild: 1)
            #expect(try TOMLTable(source: fake).string(forKey: "tracking_mode") == "fake")
            _ = try await SettingsImport(clean).process(store: store, guild: 1, checking: nil, apply: true)
            #expect(try await store.settings(for: 1).trackingMode == .clean)
        }
    }

    @Test func wordOnlyThresholdPreviewAndRoundTrip() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            try await store.observe(1)
            let baseline = """
            format = 1
            [[tallies]]
            name = "js"
            reaction = "🍵"
            words = { word = ["js"] }
            """
            let initial = try SettingsImport(Data(baseline.utf8))
            _ = try await initial.process(store: store, guild: 1, checking: nil, apply: true)
            let edited = try SettingsImport(Data((baseline + "\ntopic_threshold = 65\n").utf8))
            let preview = try await edited.process(store: store, guild: 1, checking: nil, apply: false)
            #expect(preview.changes.count == 1 && preview.changes.first?.contains("topic_threshold = 65") == true)
            #expect(try await store.tallies(for: 1).all.first?.topicThreshold == 35)
            _ = try await edited.process(store: store, guild: 1, checking: nil, apply: true)
            let file = try await SettingsFile.export(store: store, guild: 1)
            let reset = try await initial.process(store: store, guild: 1, checking: nil, apply: true)
            #expect(!reset.changes.isEmpty)
            _ = try await SettingsImport(file).process(store: store, guild: 1, checking: nil, apply: true)
            #expect(try await store.tallies(for: 1).all.first?.topicThreshold == 65)
        }
    }

    @Test func scopedWWWAndRootRulesSurviveTransfer() async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await database.withStore { store in
            try await store.observe(1)
            let rules = try [EmbedRule(site: "www.www.example.com", host: "one.org"),
                             EmbedRule(site: "example.com", host: "two.org")]
            try await store.updateSettings(for: 1) { $0.embedFixes = rules }
            let exported = try await SettingsFile.export(store: store, guild: 1)
            try await store.updateSettings(for: 1) { $0.embedFixes = [] }
            _ = try await SettingsImport(exported).process(store: store, guild: 1, checking: nil, apply: true)
            #expect(try await store.settings(for: 1).embedFixes == rules)
            #expect(try await SettingsFile.export(store: store, guild: 1) == exported)
        }
    }

    @Test("TOML import, validation and typed re-export", arguments: try SettingsFileCase.cases())
    func settingsFile(_ row: SettingsFileCase) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await row.verify(StoreContract { try await GuildStore.open(settings: database.settings) })
    }

    @Test func settingsFileCodec() throws {
        var settings = GuildSettings.defaults
        settings.styles = ["q\"\\\t\n\u{1F}🌿", "e\u{301}"]
        settings.trackingSticker = UInt64(Int64.max)
        settings.channels = [9_007_199_254_740_993]
        let document = try TOMLTable(source: SettingsFile.encode(settings, .defaults))
        #expect(try document.integer(forKey: "tracking_sticker") == Int64.max)
        #expect(try document.array(forKey: "channels").integer(atIndex: 0) == 9_007_199_254_740_993)
        #expect(try document.array(forKey: "styles").string(atIndex: 0) == settings.styles[0])
        settings.trackingSticker = .max
        #expect(throws: TransferError.self) { try SettingsFile.encode(settings, .defaults) }
        settings.trackingSticker = nil
        settings.words = (0..<1_000).map { MatchTerm(text: String(repeating: "💡", count: 90) + String($0)) }
        let tooLarge = try #require(throws: TransferError.self) { try SettingsFile.encode(settings, .defaults) }
        #expect(tooLarge.description.contains("bytes") && tooLarge.description.contains("262144"))
        var data = Data("format = 1\n#".utf8)
        data.append(Data(repeating: 32, count: SettingsFile.limit - data.count))
        _ = try SettingsImport(data)
        data.append(32)
        #expect(throws: TransferError.self) { try SettingsImport(data) }
        #expect(throws: TransferError.self) { try SettingsImport(Data([0xFF])) }
    }

    @Test func settingsImportReportsIndependentProblems() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let file = try SettingsImport(Data("""
        format = 1
        enabled = "false"
        base_chance = 99
        tracking_mode = "unknown"
        reactions = [{user = 0, reaction = "none", chance = 110}]
        embed_fixes = [{site = "bad", host = "invalid"}]
        tallies = [{name = "bad name", reaction = "none", cooldown = -1}]
        """.utf8))
        try await db.withStore { store in
            try await store.observe(1)
            let failure = try await #require(throws: TransferError.self) {
                try await file.process(store: store, guild: 1, checking: nil, apply: true)
            }
            for path in ["enabled", "base chance", "tracking_mode", "reactions[1].user", "reactions[1].reaction",
                         "reactions[1].chance", "embed_fixes[1].site", "embed_fixes[1].host",
                         "tallies[1].name", "tallies[1].cooldown", "tallies[1].reaction"] {
                #expect(failure.description.lowercased().contains(path), "Missing diagnostic for \(path)")
            }
            #expect(try await store.tallies(for: 1).all.map(\.name) == ["js"])
            #expect(try await store.settings(for: 1).baseChance == 20)
        }
    }

    @Test func settingsImportPruningAndAtomicity() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let inventory = GuildInventory(channels: [], roles: [], stickers: [])
        let file = try SettingsImport(Data("""
        format = 1
        channels = [83]
        channel_mode = "allow"
        exclusions = [{role=58}, {user=42}]
        tracking_sticker = 100
        embed_fixes = [{site="instagram.com",host="fix.example"}]
        tallies = []
        """.utf8))
        try await db.withStore { store in
            try await store.observe(1)
            await #expect(throws: TransferError.self) {
                try await file.process(store: store, guild: 1, inventory: nil, apply: true)
            }
            let preview = try await file.process(store: store, guild: 1, inventory: inventory, apply: false)
            #expect(preview.skipped.count == 3 && preview.changes.contains { $0.contains("Delete tally js") })
            #expect(try await store.tallies(for: 1).all.count == 1)
            try await store.updateSettings(for: 1) { $0.pausedForever = true; $0.bypassPrefix = "!" }
            _ = try await file.process(store: store, guild: 1, inventory: inventory, apply: true)
            let current = try await store.settings(for: 1)
            #expect(current.pausedForever && current.bypassPrefix == "!")
            #expect(current.channels.isEmpty && current.channelMode == .all && current.trackingSticker == nil)
            #expect(current.exclusions.map(\.target) == [.user(42)])
            #expect(current.embedFixes.first?.upload == false)
            let again = try await file.process(store: store, guild: 1, inventory: inventory, apply: false)
            #expect(again.changes.isEmpty)
        }
        try await db.withStore { store in
            try await store.observe(1)
            #expect(try await store.tallies(for: 1).all.isEmpty)
        }
    }
}
