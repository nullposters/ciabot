import Foundation
import Testing

@testable import CIABotCore

@Test("Fresh guild settings use the complete defaults and keep the seeded js tally separate")
private func freshGuildSettings() throws {
    let settings = GuildSettings.defaults
    try settings.validate()
    #expect(settings.enabled)
    #expect(settings.baseChance == 20)
    #expect(settings.escalation == 15)
    #expect(settings.maxChance == 90)
    #expect(settings.bypassPrefix == ">>")
    #expect(settings.words.isEmpty)
    #expect(settings.styles == Redaction.defaultStyles)
    #expect(settings.channelMode == .all)
    #expect(settings.channels.isEmpty)
    #expect(settings.pausedUntil == nil)
    #expect(!settings.pausedForever)
    #expect(settings.embedsEnabled)
    #expect(settings.embedsMode == .replace)
    #expect(settings.trackingMode == .clean)
    #expect(settings.trackingSticker == nil)
    #expect(settings.embedFixes == EmbedRules.defaults.all)
    #expect(settings.reactions.isEmpty)
    #expect(TallyDefinitions.defaults.all.map(\.name) == ["js"])
}

@Test("Settings edits survive JSON storage with their exact spelling, order and snowflakes")
private func editedGuildSettings() throws {
    let now = Date(timeIntervalSince1970: 1_800_000_000)
    var edited = GuildSettings.defaults
    edited.enabled = false
    edited.baseChance = 0
    edited.escalation = 100
    edited.maxChance = 100
    edited.bypassPrefix = ""
    edited.words = [MatchTerm(text: "js", mode: .substring), MatchTerm(text: "COFFEE")]
    edited.styles = ["É", "E\u{301}", " Mixed CASE "]
    edited.channels = [UInt64.max, 42]
    edited.channelMode = .deny
    edited.pausedUntil = now
    edited.pausedForever = true
    edited.embedsEnabled = false
    edited.embedsMode = .reply
    edited.trackingSticker = UInt64.max
    edited.embedFixes = [try EmbedRule(site: "www.www.Example.com", host: "fix.test", keepQuery: true)]
    edited.reactions = [try UserReactionRule(userID: UInt64.max, reaction: " 🇧🇦🇩 ", chance: 36)]

    let stored = try JSONEncoder().encode(edited)
    let saved = try JSONDecoder().decode(GuildSettings.self, from: stored)
    #expect(!saved.enabled)
    #expect(saved.baseChance == 0)
    #expect(saved.escalation == 100)
    #expect(saved.maxChance == 100)
    #expect(saved.bypassPrefix.isEmpty)
    #expect(saved.words.map(\.mode) == [.substring, .word])
    #expect(saved.words.map(\.text) == ["js", "COFFEE"])
    #expect(saved.styles.map { Array($0.utf8) } == edited.styles.map { Array($0.utf8) })
    #expect(saved.channels == [UInt64.max, 42])
    #expect(saved.channelMode == .deny)
    #expect(saved.pausedUntil == now)
    #expect(saved.pausedForever)
    #expect(!saved.embedsEnabled)
    #expect(saved.embedsMode == .reply)
    #expect(saved.trackingSticker == UInt64.max)
    #expect(saved.embedFixes == edited.embedFixes)
    #expect(saved.embedFixes.first?.site == "www.example.com")
    #expect(saved.reactions.map(\.userID) == [UInt64.max])
    #expect(saved.reactions.map(\.chance) == [36])
    #expect(saved.reactions.first?.reaction.reactions == ["🇧", "🇦", "🇩"])
}

@Test("Older settings receive the original reply behavior and the default embed rules")
private func olderGuildSettings() throws {
    let legacy = #"""
        {"enabled":false,"base_chance":10,"escalation":0,"max_chance":10,"bypass_prefix":"",
         "words":[{"text":"t"}],"styles":["old"],"channel_mode":"allow","channels":[99],
         "paused_forever":true,"embeds_enabled":false}
        """#
    let old = try JSONDecoder().decode(GuildSettings.self, from: Data(legacy.utf8))
    #expect(old.embedFixes == EmbedRules.defaults.all)
    #expect(old.embedsMode == .reply)
    #expect(old.words.map(\.mode) == [.word])
    #expect(old.reactions.isEmpty)
    #expect(old.trackingSticker == nil)
    #expect(!old.embedsEnabled)
    #expect(old.channelMode == .allow)
    #expect(old.styles == ["old"])

    var cleared = old
    cleared.embedFixes = []
    let saved = try JSONDecoder().decode(GuildSettings.self, from: JSONEncoder().encode(cleared))
    #expect(saved.embedFixes.isEmpty)
    #expect(saved.reactions.isEmpty)
    #expect(saved.embedsMode == .reply)
}

@Test("Only untouched legacy rules gain Facebook, and a subsequent removal persists")
private func facebookRuleUpgrade() throws {
    let oldDefaults = EmbedRules.previousDefaults.all
    func decodeOld(_ rules: [EmbedRule]) throws -> GuildSettings {
        var row = GuildSettings.defaults
        row.embedFixes = rules
        let data = try JSONEncoder().encode(row)
        var fields = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
        fields.removeValue(forKey: "tracking_mode")
        return try JSONDecoder().decode(GuildSettings.self, from: JSONSerialization.data(withJSONObject: fields))
    }
    var upgraded = try decodeOld(oldDefaults)
    #expect(upgraded.trackingMode == .clean)
    let facebook = try EmbedRule(site: "facebook.com", host: "facecot.com", upload: true)
    #expect(upgraded.embedFixes == oldDefaults + [facebook])
    upgraded.embedFixes.removeLast()
    let saved = try JSONDecoder().decode(GuildSettings.self, from: JSONEncoder().encode(upgraded))
    #expect(saved.embedFixes == oldDefaults)
    let custom = try EmbedRule(site: "facebook.com", host: "custom.example", keepQuery: true)
    let legacy = Data(#"{"site":"facebook.com","host":"custom.example","keep_query":true}"#.utf8)
    #expect(try JSONDecoder().decode(EmbedRule.self, from: legacy) == custom)
    for rules in [[], [custom], oldDefaults + [custom], Array(oldDefaults.dropFirst())] {
        #expect(try decodeOld(rules).embedFixes == rules)
    }
}

@Test("Redaction pause expires exactly at the deadline and an indefinite pause takes precedence")
private func guildPauseDeadline() {
    var settings = GuildSettings.defaults
    let now = Date(timeIntervalSince1970: 100)
    #expect(!settings.isPaused(at: now))
    settings.pausedUntil = now
    #expect(settings.isPaused(at: now.addingTimeInterval(-1)))
    #expect(!settings.isPaused(at: now))
    settings.pausedForever = true
    #expect(settings.isPaused(at: now.addingTimeInterval(1)))
    settings.pausedUntil = nil
    #expect(settings.isPaused(at: now))
}

@Test("A proposed edit reports every invalid setting together")
private func aggregateGuildProblems() throws {
    var settings = GuildSettings.defaults
    settings.baseChance = 101
    settings.escalation = -1
    settings.maxChance = -2
    settings.bypassPrefix = String(repeating: "é", count: 10) + "\u{2003}"
    settings.words = [MatchTerm(text: "\u{85}"), MatchTerm(text: String(repeating: "e\u{301}", count: 51)),
                      MatchTerm(text: "İ"), MatchTerm(text: "i", mode: .substring)]
    settings.styles = ["\u{A0}", String(repeating: "`\u{301}", count: 51), "same", "same"]
    settings.channels = [0, 42, 42]
    settings.trackingSticker = 0
    settings.embedFixes = [try EmbedRule(site: "example.com", host: "fix.test"),
                           try EmbedRule(site: "https://www.EXAMPLE.com/a", host: "other.test")]
    settings.reactions = [try UserReactionRule(userID: 7, reaction: "🇧", chance: 100),
                          try UserReactionRule(userID: 7, reaction: " 🇧 ", chance: 1)]

    do {
        try settings.validate()
        Issue.record("Expected aggregate validation to reject the edit")
    } catch {
        #expect(error.problems == [
            "Base chance must be between 0 and 100.", "Escalation must be between 0 and 100.",
            "Max chance must be between 0 and 100.", "Max chance must be at least the base chance.",
            "Bypass prefix exceeds 10 characters.", "Bypass prefix starts or ends with whitespace.",
            "Trigger word 1 is blank.", "Trigger word 1 starts or ends with whitespace.",
            "Trigger word 2 exceeds 100 characters.", "Trigger word 4 is a duplicate.",
            "Redaction style 1 is blank.", "Redaction style 2 exceeds 100 characters.",
            "Redaction style 2 contains a backtick.", "Redaction style 4 is a duplicate.",
            "Channel ID must be nonzero.", "Channel 42 is a duplicate.", "Tracking sticker ID must be nonzero.",
            "Duplicate embed rule for example.com.", "Reaction rule 2 repeats a reaction for user 7.",
        ])
    }
}

@Test("Guild lists accept the documented limits and reject every overflowing list")
private func guildListLimits() throws {
    var settings = GuildSettings.defaults
    let hundredScalars = String(repeating: "e\u{301}", count: 50)
    settings.bypassPrefix = String(repeating: "e\u{301}", count: 5)
    settings.words = [MatchTerm(text: hundredScalars)] + (1..<GuildSettings.maxWords).map { MatchTerm(text: "word\($0)") }
    settings.styles = [hundredScalars] + (1..<50).map { "style\($0)" }
    settings.channels = (1...500).map(UInt64.init)
    settings.embedFixes = try (1...20).map { try EmbedRule(site: "s\($0).test", host: "fix.test") }
    settings.reactions = try (1...25).map { try UserReactionRule(userID: UInt64($0), reaction: "👀", chance: 1) }
    try settings.validate()

    settings.words.append(MatchTerm(text: "one more"))
    settings.styles.append("one more")
    settings.channels.append(501)
    settings.embedFixes.append(try EmbedRule(site: "extra.test", host: "fix.test"))
    settings.reactions.append(try UserReactionRule(userID: 26, reaction: "👀", chance: 100))
    do {
        try settings.validate()
        Issue.record("Expected each overflowing list to be rejected")
    } catch {
        #expect(error.problems == ["At most 1000 trigger words are allowed.", "Choose between 1 and 50 redaction styles.",
                                   "At most 500 channels are allowed.", "At most 20 embed rules are allowed.",
                                   "At most 25 reaction rules are allowed."])
    }
    var noStyles = GuildSettings.defaults
    noStyles.styles = []
    #expect(throws: GuildSettings.ValidationError.self) { try noStyles.validate() }
}

@Test("Stored settings reject invalid modes, rules and invalid combinations")
private func invalidStoredGuildSettings() throws {
    let data = try JSONEncoder().encode(GuildSettings.defaults)
    let original = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
    let invalidFields: [(String, Any)] = [
        ("base_chance", 91), ("channel_mode", "unknown"), ("embeds_mode", "unknown"),
        ("words", [["text": "t", "mode": "unknown"]]), ("embed_fixes", NSNull()),
        ("embed_fixes", [["site": "x.test", "host": "x.test"]]),
        ("reactions", [["user": 0, "chance": 10, "reaction": "👀"]]),
        ("reactions", [["user": 1, "chance": 0, "reaction": "👀"]]),
        ("reactions", [["user": 1, "chance": 10, "reaction": "plain"]]),
    ]
    for (key, invalid) in invalidFields {
        var row = original
        row[key] = invalid
        let bytes = try JSONSerialization.data(withJSONObject: row)
        #expect(throws: (any Error).self) { try JSONDecoder().decode(GuildSettings.self, from: bytes) }
    }
}

@Test("Tally JSON restores the validated definition, reaction and matcher")
private func storedTallyDefinition() throws {
    let original = try TallyDefinition(name: "js", words: [MatchTerm(text: "jS", mode: .substring)], reaction: "🇧🇦🇩",
                                       header: "Biggest JS enjoyers", cooldownSeconds: 59, skipURLs: true)
    let data = try JSONEncoder().encode(original)
    let loaded = try JSONDecoder().decode(TallyDefinition.self, from: data)
    #expect(loaded.name == original.name)
    #expect(loaded.words.map(\.text) == ["jS"])
    #expect(loaded.words.map(\.mode) == [.substring])
    #expect(loaded.reaction.reactions == ["🇧", "🇦", "🇩"])
    #expect(loaded.header == original.header)
    #expect(loaded.cooldownSeconds == 59)
    #expect(loaded.skipURLs)
    #expect(try TallyDefinitions([loaded]).matching(in: "nodejs").map(\.name) == ["js"])

    var row = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
    row["words"] = []
    let invalid = try JSONSerialization.data(withJSONObject: row)
    #expect(throws: TallyDefinition.ValidationError.invalidWordCount) {
        try JSONDecoder().decode(TallyDefinition.self, from: invalid)
    }
}

@Test private func randomRedactionSettings() async throws {
    struct Fixture: Decodable { let default_chances: [String: Int] }
    let defaults = try SharedFixtures.load("random_redact.json", as: Fixture.self).default_chances
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    try await db.withStore { store in
        let initial = try await store.observe(673)
        #expect(initial.randomChance == defaults["random"] && initial.randomWordChance == defaults["random_word"])
        try await store.recordMatch("js", for: 673, originalAuthorID: 4, at: Date())
    }
    try await db.withSQL { connection in
        _ = try await connection.query("""
            UPDATE guilds SET settings = json_set(json_remove(settings, '$.random_mode', '$.random_chance',
            '$.random_word_chance', '$.tracking_sticker_chance', '$.tracking_sticker_cooldown'), '$.embed_fixes',
            json('[{"site":"instagram.com","host":"modified.test"},{"site":"else.test","host":"fixed.test"}]'))
            """)
    }
    try await db.withStore { store in
        let old = try await store.observe(673)
        #expect(old.randomChance == defaults["random"] && old.randomWordChance == defaults["random_word"])
        #expect(old.randomMode == .words && old.trackingStickerChance == 100 && old.trackingStickerCooldown == 0)
        #expect(old.embedFixes.map(\.upload) == [true, false])
        let rule = try EmbedRule(site: "instagram.com", host: "modified.test", upload: false)
        try await store.updateSettings(for: 673) {
            $0.randomChance = 0
            $0.randomWordChance = 10_000
            $0.randomMode = .keywords
            $0.trackingStickerChance = 1
            $0.trackingStickerCooldown = 604_800
            $0.embedFixes = [rule]
        }
        await #expect(throws: GuildSettings.ValidationError.self) {
            try await store.updateSettings(for: 673) {
                $0.randomChance = -1
                $0.randomWordChance = 10_001
                $0.trackingStickerChance = 101
                $0.trackingStickerCooldown = -1
            }
        }
    }
    try await db.withStore { store in
        let saved = try await store.observe(673)
        #expect(saved.randomChance == 0 && saved.randomWordChance == 10_000 && saved.randomMode == .keywords)
        #expect(saved.trackingStickerChance == 1 && saved.trackingStickerCooldown == 604_800)
        #expect(saved.embedFixes.map(\.upload) == [false])
        #expect(try await store.rankedCandidates("js", for: 673).entries.first?.count == 1)
    }
}
