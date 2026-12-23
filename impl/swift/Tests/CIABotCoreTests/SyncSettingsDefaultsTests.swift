import Foundation
import Testing
@testable import CIABotCore

@Suite struct SyncSettingsDefaultsTests {
    private let inventory = GuildInventory(channels: [7], roles: [], stickers: [])

    @Test("Python sync exports clear omitted dossier settings", arguments: [false, true], [false, true])
    func syncExportDefaults(push: Bool, keepInterest: Bool) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let file = pythonExport(keepInterest: keepInterest)
        let event: SyncEvent = push ? .state(settings: file, data: ActivityDataFile()) : .settings(file)
        let bytes = try SyncEnvelope.encode(guild: 1, events: [event])
        let envelope = try #require(SyncEnvelope.decode(bytes, guild: 1))
        try await db.withStore { store in
            try await configureDossiers(store)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0)

            let skipped = try await store.applySync(envelope, guild: 1, channel: 2, message: 10,
                                                    now: Date(timeIntervalSince1970: 1_765_000_000), inventory: inventory)
            #expect(skipped.isEmpty)
            let settings = try await store.settings(for: 1)
            #expect(settings.dossiersEnabled == keepInterest)
            #expect(settings.dossierInterests == (keepInterest ? ["Gardening"] : []))
            #expect(settings.dossierExamples.isEmpty)
            #expect(settings.dossierReactions.isEmpty)
            #expect(settings.dossierChannels.isEmpty)
            #expect(settings.randomMode == .words)
        }
    }

    @Test("An ordinary settings import preserves omitted dossier settings")
    func selectiveImport() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await configureDossiers(store)
            let file = try SettingsImport(Data(pythonExport(keepInterest: false).utf8))
            _ = try await file.process(store: store, guild: 1, inventory: inventory, apply: true)

            let settings = try await store.settings(for: 1)
            #expect(settings.dossiersEnabled)
            #expect(settings.dossierInterests == ["Gardening"])
            #expect(settings.dossierExamples == [.init(interest: "Gardening", examples: ["growing tomatoes"])])
            #expect(settings.dossierReactions == [.init(interest: "music", reaction: "🎵")])
            #expect(settings.dossierChannels == [7])
            #expect(settings.randomMode == .keywords)
        }
    }

    private func configureDossiers(_ store: GuildStore) async throws {
        try await store.observe(1)
        try await store.updateSettings(for: 1) {
            $0.dossiersEnabled = true
            $0.dossierInterests = ["Gardening"]
            $0.dossierExamples = [.init(interest: "Gardening", examples: ["growing tomatoes"])]
            $0.dossierReactions = [.init(interest: "music", reaction: "🎵")]
            $0.dossierChannels = [7]
            $0.randomMode = .keywords
        }
    }

    // Both variants come from Python's settings_file.dump with empty tallies and embed fixes.
    private func pythonExport(keepInterest: Bool) -> String {
        let dossiers = keepInterest ? "\ndossiers_enabled = true\ndossier_interests = [\n    \"Gardening\",\n]" : ""
        return """
        format = 1
        enabled = true
        base_chance = 20
        escalation = 15
        max_chance = 90
        random_chance = 50
        random_word_chance = 800
        bypass_prefix = ">>"
        styles = [
            "[REDACTED]",
        ]
        channel_mode = "all"
        channels = []
        channels_cover = "redaction"
        tallies_enabled = true
        embeds_enabled = true
        embeds_mode = "replace"
        reactions_enabled = true\(dossiers)
        tracking_sticker = 0
        tracking_sticker_chance = 100
        tracking_sticker_cooldown = 0
        embed_fixes = []
        reactions = []
        exclusions = []
        tallies = []

        [words]
        word = []
        substring = []

        """
    }
}
