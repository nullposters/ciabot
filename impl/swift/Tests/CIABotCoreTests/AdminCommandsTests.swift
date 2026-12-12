import Foundation
import Testing

@testable import CIABotCore

private struct AdminSession {
    let store: GuildStore
    let definitions = CommandDefinitions(commandName: "agency")
    let guild: UInt64 = 41
    let now = Date(timeIntervalSince1970: 1_800_000_000)

    func run(
        _ path: String, _ options: [String: CommandValue] = [:], at time: Date? = nil,
        stickers: [CommandSticker] = [], focused: String? = nil
    ) async throws -> CommandResponse {
        let request = try definitions.request(
            guildID: guild, root: path == "status" ? "agency" : "agency-admin",
            path: path.split(separator: " ").map(String.init), options: options, focused: focused
        )
        return try await AdminCommands.handle(request, store: store, now: time ?? now, stickers: stickers)
    }

    @discardableResult
    func message(
        _ path: String, _ options: [String: CommandValue] = [:], at time: Date? = nil,
        stickers: [CommandSticker] = []
    ) async throws -> CommandMessage {
        let response = try await run(path, options, at: time, stickers: stickers)
        let message: CommandMessage? = if case .message(let reply) = response { reply } else { nil }
        let reply = try #require(message)
        #expect(reply.ephemeral)
        #expect(!reply.mentionsAllowed)
        return reply
    }

    func rejection(_ path: String, _ options: [String: CommandValue] = [:]) async throws -> String {
        let error = try await #require(throws: CommandInputError.self) { try await run(path, options) }
        return error.description
    }
}

private func withAdminSession(_ body: (AdminSession) async throws -> Void) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        let session = AdminSession(store: store)
        try await store.observe(session.guild)
        try await body(session)
    }
}

@Test("Status shows current settings and tallies, and off takes precedence over both kinds of pause")
private func adminStatusAndPause() async throws {
    try await withAdminSession { session in
        let initial = try await session.message("status").content
        for field in ["watching", "20%", "15%", "90%", "Trigger words 0", "styles 15", "tallies 1",
                      "Bypass prefix >>", "Embed fixes on", "rules \(EmbedRules.defaults.all.count)", "tracking mode clean"] {
            #expect(initial.contains(field))
        }
        try await session.store.deleteTally("js", for: session.guild)
        try await session.message("words add", ["text": .string("secret")])
        try await session.message("styles add", ["text": .string("[hidden]")])
        try await session.message("embeds remove", ["site": .string("x.com")])
        let paused = try await session.message("pause", ["duration": .string("1h30m")]).content
        let end = session.now.addingTimeInterval(5400)
        #expect(paused.contains("<t:1800005400:f>"))
        #expect(try await session.message("status").content.contains("paused until <t:1800005400:f>"))
        #expect(try await session.message("status", at: end).content.contains("watching"))
        let zeroError = try await session.rejection("pause", ["duration": .string("0s")])
        #expect(zeroError.contains("zero"))
        #expect(try await session.store.settings(for: session.guild).pausedUntil == end)

        try await session.message("set", ["enabled": .boolean(false), "bypass_prefix": .string("OFF"), "embeds": .boolean(false)])
        let off = try await session.message("status").content
        for field in ["Redaction is off.", "Trigger words 1", "styles 16", "tallies 0", "Bypass prefix off",
                      "Embed fixes off", "rules \(EmbedRules.defaults.all.count - 1)"] {
            #expect(off.contains(field))
        }
        let forever = try await session.message("pause", ["duration": .string(" FoReVeR ")]).content
        #expect(forever.contains("/agency-admin resume"))
        let indefinite = try await session.store.settings(for: session.guild)
        #expect(indefinite.pausedForever)
        #expect(indefinite.pausedUntil == nil)
        #expect(try await session.message("status").content.contains("Redaction is off."))
        try await session.message("set", ["enabled": .boolean(true)])
        #expect(try await session.message("status").content.contains("paused until resumed"))

        try await session.message("pause", ["duration": .string("1s")])
        #expect(try await !session.store.settings(for: session.guild).pausedForever)
        try await session.message("resume")
        try await session.message("resume")
        let resumed = try await session.store.settings(for: session.guild)
        #expect(resumed.pausedUntil == nil)
        #expect(!resumed.pausedForever)
        #expect(try await session.message("status").content.contains("watching"))
    }
}

@Test("Settings show each old and new value, and multiple validation failures roll back the entire change")
private func adminSetValidation() async throws {
    try await withAdminSession { session in
        let missingOption = try await session.rejection("set")
        #expect(missingOption.contains("/agency-admin set"))
        let reply = try await session.message("set", [
            "base_chance": .integer(5), "escalation": .integer(0), "max_chance": .integer(10),
            "bypass_prefix": .string("oFf"), "enabled": .boolean(false), "embeds": .boolean(false), "embeds_mode": .string("reply"),
            "tracking_mode": .string("fake"),
        ]).content
        let expected = ["Base chance 20% → 5%", "Escalation 15% → 0%", "Max chance 90% → 10%",
                        "Bypass prefix >> → off", "Redaction on → off", "Embed fixes on → off", "Embed mode replace → reply",
                        "Tracking mode clean → fake"]
        #expect(reply.components(separatedBy: "\n") == expected)
        let invalid = try await session.rejection("set", [
            "base_chance": .integer(30), "bypass_prefix": .string(" !"), "embeds": .boolean(true),
        ])
        #expect(invalid.contains("Max chance must be at least the base chance."))
        #expect(invalid.contains("Bypass prefix starts or ends with whitespace."))
        let saved = try await session.store.settings(for: session.guild)
        #expect(saved.baseChance == 5)
        #expect(saved.escalation == 0)
        #expect(saved.maxChance == 10)
        #expect(saved.bypassPrefix.isEmpty)
        #expect(!saved.enabled)
        #expect(!saved.embedsEnabled)
        #expect(saved.embedsMode == .reply)
        #expect(saved.trackingMode == .fake)
        #expect(try await session.message("status").content.contains("tracking mode fake"))
        #expect(try await session.message("set", ["tracking_mode": .string("clean")]).content == "Tracking mode fake → clean")
        #expect(saved.embedFixes == EmbedRules.defaults.all)
    }
}

@Test("Word and style commands preserve spelling and order and enforce their distinct comparison rules")
private func adminWordsAndStyles() async throws {
    try await withAdminSession { session in
        #expect(try await session.message("words list").content.contains("/agency-admin words add"))
        try await session.message("words add", ["text": .string("  Dirty\u{a0}\tBomb\n"), "match": .string("substring")])
        try await session.message("words add", ["text": .string("Second")])
        let duplicate = try await session.rejection("words add", ["text": .string("DIRTY  bomb")])
        #expect(duplicate.contains("duplicate"))
        let words = try await session.message("words list").content
        #expect(words.components(separatedBy: "\n") == ["Trigger words", "Dirty Bomb (substring)", "Second (word)"])
        try await session.message("words remove", ["text": .string("dirty\nBOMB")])
        #expect(try await session.rejection("words remove", ["text": .string("unknown")]).contains("/agency-admin words list"))
        #expect(try await session.store.settings(for: session.guild).words.map(\.text) == ["Second"])

        try await session.store.updateSettings(for: session.guild) { $0.words.append(MatchTerm(text: "Old  Word")) }
        #expect(try await session.rejection("words add", ["text": .string("old word")]).contains("duplicate"))
        try await session.message("words remove", ["text": .string("Old Word")])
        #expect(try await session.store.settings(for: session.guild).words.map(\.text) == ["Second"])

        try await session.store.updateSettings(for: session.guild) { $0.styles = ["Last"] }
        #expect(try await session.rejection("styles remove", ["text": .string("last")]).contains("/agency-admin styles list"))
        #expect(try await session.rejection("styles remove", ["text": .string("Last")]).contains("1 and 50"))
        let decomposed = "e\u{301}"
        try await session.message("styles add", ["text": .string(" \(decomposed) ")])
        try await session.message("styles add", ["text": .string("é")])
        #expect(try await session.rejection("styles add", ["text": .string("é")]).contains("duplicate"))
        #expect(try await session.rejection("styles add", ["text": .string("bad`style")]).contains("backtick"))
        try await session.message("styles remove", ["text": .string(" é ")])
        let styles = try await session.message("styles list").content
        #expect(styles.utf8.elementsEqual("Redaction styles\nLast\n\(decomposed)".utf8))
    }
}

@Test("Channel commands refuse conflicting modes, threads and duplicates, and restore all when the final channel is cleared")
private func adminChannelSelection() async throws {
    try await withAdminSession { session in
        let first: [String: CommandValue] = ["channel": .channel(id: 12, type: 0)]
        let second: [String: CommandValue] = ["channel": .channel(id: 42, type: 5)]
        #expect(try await session.message("channels list").content.contains("all"))
        try await session.message("channels allow", first)
        #expect(try await session.rejection("channels allow", first).contains("already listed"))
        #expect(try await session.rejection("channels deny", second).contains("/agency-admin channels clear"))
        #expect(try await session.rejection("channels allow", ["channel": .channel(id: 1, type: 11)]).contains("thread"))
        try await session.message("channels allow", second)
        let list = try await session.message("channels list").content
        #expect(list.components(separatedBy: "\n") == ["Channel mode allow", "<#12>", "<#42>"])
        try await session.message("channels clear", first)
        #expect(try await session.message("channels list").content == "Channel mode allow\n<#42>")
        try await session.message("channels clear", second)
        #expect(try await session.message("channels list").content == "Channel mode all")
        try await session.message("channels deny", first)
        #expect(try await session.message("channels list").content == "Channel mode deny\n<#12>")
        try await session.message("channels clear")
        #expect(try await session.message("channels list").content == "Channel mode all")
    }
}

@Test("Embed rules normalize pasted URLs, update in place, report both old and new rules and reject invalid changes")
private func adminEmbedRules() async throws {
    try await withAdminSession { session in
        let invalid = try await session.rejection("embeds add", ["site": .string("local"), "host": .string("bad!")])
        #expect(invalid.contains("site domain"))
        #expect(invalid.contains("host domain"))
        #expect(try await session.rejection("embeds add", ["site": .string("x.com"), "host": .string("cdn.x.com")]).contains("outside"))
        try await session.message("embeds add", ["site": .string("new.test"), "host": .string("new-fixer.test")])
        let edit = try await session.message("embeds add", [
            "site": .string(" HTTPS://www.X.COM/123 "), "host": .string("http://NEW-FIXER.test/post"), "keep_query": .boolean(true),
        ]).content
        #expect(edit.contains("x.com → fxtwitter.com (keep query off, upload off)"))
        #expect(edit.contains("x.com → new-fixer.test (keep query on, upload off)"))
        let saved = try await session.store.settings(for: session.guild)
        #expect(saved.embedFixes.map(\.site) == EmbedRules.defaults.all.map(\.site) + ["new.test"])
        #expect(saved.embedFixes.last?.keepQuery == false)
        let list = try await session.message("embeds list").content
        let lines = list.components(separatedBy: "\n")
        #expect(lines.dropFirst(3).first == "x.com → new-fixer.test (keep query on, upload off)")
        #expect(lines.last == "new.test → new-fixer.test (keep query off, upload off)")
        try await session.message("embeds remove", ["site": .string("WWW.NEW.TEST/path")])
        #expect(try await session.rejection("embeds remove", ["site": .string("new.test")]).contains("No embed fix"))
    }
}

@Test("Tracking stickers resolve from the server by ID or name, offer matching suggestions, and clear on omission")
private func adminTrackingSticker() async throws {
    try await withAdminSession { session in
        let stickers = [CommandSticker(id: 91, name: "Wave"), CommandSticker(id: 27, name: "Surprised"), CommandSticker(id: 37, name: "wave")]
        try await session.message("embeds sticker", ["sticker": .string("91")], stickers: stickers)
        #expect(try await session.store.settings(for: session.guild).trackingSticker == 91)
        try await session.message("embeds sticker", ["sticker": .string("sUrPrIsEd")], stickers: stickers)
        for query in ["999", "other", "wave"] {
            await #expect(throws: CommandInputError.self) {
                try await session.run("embeds sticker", ["sticker": .string(query)], stickers: stickers)
            }
        }
        let query = try await session.run("embeds sticker", ["sticker": .string("aV")], stickers: stickers, focused: "sticker")
        #expect(query == .autocomplete([CommandChoice(name: "Wave", value: "91"), CommandChoice(name: "wave", value: "37")]))
        let id = try await session.run("embeds sticker", ["sticker": .string("27")], stickers: stickers, focused: "sticker")
        #expect(id == .autocomplete([CommandChoice(name: "Surprised", value: "27")]))
        #expect(try await session.store.settings(for: session.guild).trackingSticker == 27)
        try await session.message("embeds sticker")
        #expect(try await session.store.settings(for: session.guild).trackingSticker == nil)
    }
}

@Test("Member reaction rules update chances in place, display mentions and remove one reaction or every reaction for a member")
private func adminMemberReactions() async throws {
    try await withAdminSession { session in
        let first: [String: CommandValue] = ["user": .user(3), "reaction": .string(" 👀 ")]
        let second: [String: CommandValue] = ["user": .user(5), "reaction": .string("👀")]
        let last: [String: CommandValue] = ["user": .user(3), "reaction": .string("🇧🇦🇩")]
        #expect(try await session.message("reactions list").content.contains("/agency-admin reactions add"))
        try await session.message("reactions add", first)
        try await session.message("reactions add", second)
        try await session.message("reactions add", last)
        let updated = try await session.message("reactions add", ["user": .user(3), "reaction": .string("👀"), "chance": .integer(25)])
        #expect(updated.content.contains("100% → 25%"))
        #expect(try await session.rejection("reactions add", ["user": .user(3), "reaction": .string("abc")]).contains("emoji"))
        #expect(try await session.rejection("reactions add", ["user": .user(3), "reaction": .string("👀"), "chance": .integer(0)]).contains("chance"))
        let list = try await session.message("reactions list").content
        #expect(list.components(separatedBy: "\n") == ["Member reactions", "<@3> · 👀 · 25%", "<@5> · 👀 · 100%", "<@3> · 🇧🇦🇩 · 100%"])
        try await session.message("reactions remove", first)
        #expect(try await session.rejection("reactions remove", first).contains("No matching reaction"))
        try await session.message("reactions add", first)
        try await session.message("reactions remove", ["user": .user(3)])
        #expect(try await session.message("reactions list").content == "Member reactions\n<@5> · 👀 · 100%")
        #expect(try await session.rejection("reactions remove", ["user": .user(3)]).contains("No matching reaction"))
    }
}

@Test("Long lists attach the full configuration in order")
private func adminLongList() async throws {
    try await withAdminSession { session in
        let words = (1...50).map { MatchTerm(text: "word \($0) " + String(repeating: "é", count: 40)) }
        try await session.store.updateSettings(for: session.guild) { $0.words = words }
        let reply = try await session.message("words list")
        let file = try #require(reply.attachment)
        let expected = (["Trigger words"] + words.map { "\($0.text) (word)" }).joined(separator: "\n")
        #expect(file.filename == "words.txt")
        #expect(file.data == Data(expected.utf8))
        #expect(reply.content.unicodeScalars.count <= 2000)
    }
}

@Test("Concurrent moderator commands both apply to the latest guild settings")
private func concurrentAdminCommands() async throws {
    try await withAdminSession { session in
        async let first = session.message("words add", ["text": .string("first")])
        async let second = session.message("words add", ["text": .string("second")])
        _ = try await (first, second)
        let words = try await session.store.settings(for: session.guild).words
        #expect(words.map(\.text).sorted() == ["first", "second"])
    }
}

@Test("Bulk and single edits apply to current capacity and report each outcome")
private func bulkTriggerCommands() async throws {
    try await withAdminSession { bot in
        try await bot.store.updateSettings(for: bot.guild) { settings in
            settings.words = (1...997).map { MatchTerm(text: "w\($0)") }
        }
        async let single = bot.message("words add", ["text": .string("single")])
        async let bulk = bot.message("words add-bulk", ["words": .string("w1,Tea,tea,Bun"), "match": .string("substring")])
        let (_, result) = try await (single, bulk)
        #expect(result.content.contains("Added 2 (substring mode)"))
        #expect(result.content.contains("Last added: Bun") && result.content.contains("Already listed: 1. Repeated: 1."))
        let words = try await bot.store.settings(for: bot.guild).words
        #expect(words.count == 1000 && words.suffix(3).filter { $0.mode == .substring }.map(\.text) == ["Tea", "Bun"])
        let none = try await bot.message("words add-bulk", ["words": .string("w1,new,NEW")])
        #expect(none.content.contains("Added 0 (word mode), 1000 total"))
        #expect(none.content.contains("Already listed: 1. Repeated: 1. Too long: 0. Cut off at the 1000-word limit: 1."))
        #expect(!none.content.contains("Last added"))
    }
}

@Test("Embed rule upload omission preserves old values and sticker edits preserve omitted fields")
private func embedDeliveryCommandOptions() async throws {
    try await withAdminSession { bot in
        let rule: [String: CommandValue] = ["site": .string("instagram.com"), "host": .string("example.test")]
        #expect(try await bot.message("embeds add", rule).content.contains("upload on"))
        var disabled = rule
        disabled["upload"] = .boolean(false)
        _ = try await bot.message("embeds add", disabled)
        #expect(try await bot.message("embeds add", rule).content.contains("upload off"))
        _ = try await bot.message("embeds sticker", ["sticker": .string("45"), "chance": .integer(1), "cooldown": .string("1w")],
                                  stickers: [CommandSticker(id: 45, name: "Track")])
        #expect(try await bot.message("embeds sticker", ["chance": .integer(25)]).content == "Tracking sticker: 45. Chance: 25%. Cooldown: 604800s.")
        _ = try await bot.rejection("embeds sticker", ["chance": .integer(60), "cooldown": .string("8d")])
        #expect(try await bot.message("embeds sticker").content == "Tracking sticker: off. Chance: 25%. Cooldown: 604800s.")
    }
}

@Test("A single add racing a bulk add at the limit never commits a partial trigger")
private func competingBulkTriggerCapacity() async throws {
    try await withAdminSession { bot in
        try await bot.store.updateSettings(for: bot.guild) { $0.words = (1...999).map { MatchTerm(text: "w\($0)") } }
        async let bulkReply = bot.message("words add-bulk", ["words": .string("long phrase,second,W1"), "match": .string("substring")])
        async let singleReply: String? = try? bot.message("words add", ["text": .string("single")]).content
        let (bulk, single) = try await (bulkReply, singleReply)
        let words = try await bot.store.settings(for: bot.guild).words
        #expect(words.count == 1000)
        #expect(bulk.content.contains("Already listed: 1."))
        if single != nil {
            #expect(words.last?.text == "single")
            #expect(bulk.content.contains("Added 0") && bulk.content.contains("limit: 2"))
        } else {
            #expect(words.last?.text == "long phrase" && words.last?.mode == .substring)
            #expect(bulk.content.contains("Added 1") && bulk.content.contains("limit: 1"))
        }
    }
}

@Test("Removing a dossier interest uses the same spelling identity as validation")
private func dossierInterestIdentity() async throws {
    try await withAdminSession { bot in
        for name in ["Straße", "STRASSE"] {
            _ = try await bot.message("dossiers add-interest", ["text": .string(name)])
        }
        _ = try await bot.message("dossiers remove-interest", ["text": .string("strasse")])
        let saved = try await bot.store.settings(for: bot.guild)
        #expect(saved.dossierInterests == ["Straße"])
    }
}
