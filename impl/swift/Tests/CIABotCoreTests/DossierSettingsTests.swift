import Foundation
import Testing
import TOMLDecoder
@testable import CIABotCore

private struct DossierSettingsCase: Decodable, Sendable, CustomTestStringConvertible {
    struct Fields: Decodable, Equatable, Sendable {
        let dossier_interests: [String]
        let dossier_examples: [DossierExamples]
        let dossier_reactions: [DossierReaction]
        let dossier_channels: [UInt64]
    }

    let name, file: String
    let before: String?
    let invalid: Bool?
    let want: Fields?
    let left_out: [String]?
    let examples_of: [String: [String]]?
    var testDescription: String { name }

    static func cases() throws -> [Self] {
        struct Cases: Decodable { let settings_files: [DossierSettingsCase] }
        let rows = try SharedFixtures.load("dossiers.json", as: Cases.self).settings_files
        try #require(rows.count >= 25)
        return rows
    }
}

@Suite struct DossierSettingsTests {
    @Test(arguments: try DossierSettingsCase.cases())
    fileprivate func dossierSettingsFile(_ row: DossierSettingsCase) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        let inventory = GuildInventory(channels: Set(1...50), roles: [], stickers: [])
        var saved: Data?
        try await database.withStore { store in
            try await store.observe(99)
            if let before = row.before {
                _ = try await SettingsImport(Data(before.utf8)).process(store: store, guild: 99, inventory: inventory, apply: true)
            }
            let initial = try await SettingsFile.export(store: store, guild: 99)
            let result: SettingsImport.Result
            do {
                result = try await SettingsImport(Data(row.file.utf8)).process(store: store, guild: 99, inventory: inventory, apply: true)
            } catch let error as TransferError {
                #expect(row.invalid == true, "\(error)")
                #expect(try await SettingsFile.export(store: store, guild: 99) == initial)
                saved = initial
                return
            }
            #expect(row.invalid != true)
            #expect(result.ignored.isEmpty)
            #expect(result.skipped.compactMap { $0.split(separator: ":").first.map(String.init) } == (row.left_out ?? []))
            let bytes = try await SettingsFile.export(store: store, guild: 99)
            let actual = try TOMLDecoder().decode(DossierSettingsCase.Fields.self, from: bytes)
            #expect(actual == row.want)
            if let examples = row.examples_of {
                let settings = try await store.settings(for: 99)
                let topics = DossierInterests.all(settings.dossierInterests, examples: settings.dossierExamples)
                for (name, want) in examples { #expect(topics.first { $0.name == name }?.examples == want) }
            }
            saved = bytes
        }
        try await database.withStore { store in
            let reopened = try await SettingsFile.export(store: store, guild: 99)
            #expect(reopened == saved)
        }
    }

    @Test("Dossier reaction problems refer to their original file rows")
    func dossierReactionDiagnostics() throws {
        let file = try SettingsImport(Data("""
            format = 1
            random_chance = -1

            [[dossier_reactions]]
            interest = "pets"
            reaction = "🐾 🐶"

            [[dossier_reactions]]
            interest = "gaming"
            reaction = "🎮"

            [[dossier_reactions]]
            interest = "Gaming"
            reaction = "👾"
            """.utf8))
        var settings = GuildSettings.defaults
        var tallies = TallyDefinitions.defaults
        let error = #expect(throws: TransferError.self) {
            try file.project(guild: 99, inventory: nil, settings: &settings, tallies: &tallies)
        }
        #expect(error?.problems == [
            "dossier_reactions[1].reaction must be an emoji or spelled word.",
            "dossier_reactions[3] repeats an interest.",
            "Random chance must be between 0 and 10000 hundredths of a percent.",
        ])
    }

    @Test("A malformed dossier row does not shift the diagnostic for the next invalid reaction")
    func malformedDossierRow() throws {
        let file = try SettingsImport(Data("""
            format = 1
            dossier_reactions = [
                7,
                { interest = "gaming", reaction = "🎮" },
                { interest = "pets", reaction = "🐾 🐶" },
            ]
            """.utf8))
        var settings = GuildSettings.defaults
        var tallies = TallyDefinitions.defaults
        let error = #expect(throws: TransferError.self) {
            try file.project(guild: 99, inventory: nil, settings: &settings, tallies: &tallies)
        }
        #expect(error?.problems == [
            "dossier_reactions[1] must be a table.",
            "dossier_reactions[3].reaction must be an emoji or spelled word.",
        ])
    }

    @Test func legacyGuildSettings() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossierInterests = ["Zelda"] }
        }
        try await db.withSQL { sql in
            _ = try await sql.query("""
                UPDATE guilds SET settings = json_remove(settings, '$.dossier_examples', '$.dossier_reactions', '$.dossier_channels')
                WHERE id = '1'
                """)
        }
        try await db.withStore { store in
            let settings = try await store.settings(for: 1)
            #expect(settings.dossierInterests == ["Zelda"])
            #expect(settings.dossierChannels.isEmpty && settings.dossierExamples.isEmpty && settings.dossierReactions.isEmpty)
        }
    }

    @Test func dossierInventory() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let file = try SettingsImport(Data("format = 1\nchannel_mode = \"allow\"\nchannels = [4]\ndossier_channels = [1,3]\n".utf8))
        #expect(file.requestedChannels == [1, 3, 4])
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossierChannels = [2] }
            await #expect(throws: TransferError.self) {
                try await file.process(store: store, guild: 1, inventory: nil, apply: true)
            }
            #expect(try await store.settings(for: 1).dossierChannels == [2])
            let result = try await file.process(store: store, guild: 1,
                                                inventory: .init(channels: [1, 4], roles: [], stickers: []), apply: true)
            #expect(result.skipped == ["dossier_channels: unknown channel 3"])
            #expect(try await store.settings(for: 1).dossierChannels == [1])
        }
    }
}
