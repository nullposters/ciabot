import Foundation
import Testing

@testable import CIABotCore

private struct TallyInteractions {
    let store: GuildStore
    let guildID: UInt64

    func send(
        _ command: String, tally: String? = nil, options: [String: CommandValue] = [:], focused: String? = nil
    ) async throws -> CommandResponse {
        var values = options
        if let tally { values["tally"] = .string(tally) }
        let leaderboard = command == "leaderboard"
        let request = try CommandDefinitions().request(
            guildID: guildID, root: leaderboard ? "cia" : "cia-admin", path: leaderboard ? [command] : ["tally", command],
            options: values, focused: focused
        )
        return try await TallyCommands.handle(request, store: store)
    }

    @discardableResult
    func message(_ command: String, tally: String? = nil, options: [String: CommandValue] = [:]) async throws -> CommandMessage {
        let response = try await send(command, tally: tally, options: options)
        let message: CommandMessage? = if case .message(let body) = response { body } else { nil }
        let body = try #require(message)
        #expect(body.ephemeral == (command != "leaderboard"))
        #expect(!body.mentionsAllowed)
        return body
    }

    func create(_ name: String, words: String = "coffee", reaction: String = "☕", match: String? = nil) async throws {
        var options: [String: CommandValue] = ["name": .string(name), "words": .string(words), "reaction": .string(reaction)]
        if let match { options["match"] = .string(match) }
        try await message("create", options: options)
    }
}

private func withTallyCommands(_ body: (TallyInteractions) async throws -> Void) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        try await store.observe(1)
        try await body(TallyInteractions(store: store, guildID: 1))
    }
}

@Test("Create and edit tallies with normalized names, trimmed phrases, modes and private listings")
private func configureTallyCommands() async throws {
    try await withTallyCommands { bot in
        try await bot.create(" \tCOFFEE-2 ", words: ", Dark \n\t Roast, , brew ,", reaction: "  ☕\n", match: "substring")
        let initial = try #require(try await bot.store.tallies(for: 1).all.last)
        #expect(initial.name == "coffee-2")
        #expect(initial.words.map(\.text) == ["Dark Roast", "brew"])
        #expect(initial.words.map(\.mode) == [.substring, .substring])
        #expect(initial.reaction.stored == "☕")
        #expect(initial.header.isEmpty && initial.cooldownSeconds == 0 && !initial.skipURLs)
        try await bot.message("words-add", tally: " Coffee-2 ", options: ["words": .string(" mug,\u{00a0}DRIP\t coffee ,,")])
        try await bot.message("words-add", tally: "coffee-2", options: ["words": .string("latte"), "match": .string("substring")])
        try await bot.message("words-remove", tally: "COFFEE-2", options: ["words": .string(" dark  roast, ,MUG")])
        try await bot.message("reaction", tally: " Coffee-2", options: ["reaction": .string("  <a:brew:23> ")])
        try await bot.message("header", tally: "coffee-2", options: ["text": .string("\n **Brew club** @everyone  ")])
        try await bot.message("cooldown", tally: "coffee-2", options: ["duration": .string("1h30m")])
        try await bot.message("skip-urls", tally: "coffee-2", options: ["enabled": .boolean(true)])
        let tally = try #require(try await bot.store.tallies(for: 1).all.last)
        #expect(tally.words.map(\.text) == ["brew", "DRIP coffee", "latte"])
        #expect(tally.words.map(\.mode) == [.substring, .word, .substring])
        #expect(tally.reaction.stored == "<a:brew:23>")
        #expect(tally.header == "**Brew club** @everyone")
        #expect(tally.cooldownSeconds == 5_400 && tally.skipURLs)
        let list = try await bot.message("list")
        #expect(list.content.contains("js · 🇧🇦🇩 · js (substring)"))
        #expect(list.content.contains("coffee-2 · <a:brew:23> · brew (substring), DRIP coffee, latte (substring) · cooldown 5400s · skips URLs"))
        #expect(list.attachment == nil)
        try await bot.message("header", tally: "coffee-2")
        try await bot.message("skip-urls", tally: "coffee-2", options: ["enabled": .boolean(false)])
        let cleared = try #require(try await bot.store.tallies(for: 1).all.last)
        #expect(cleared.header.isEmpty && !cleared.skipURLs)
    }
}

@Test("Multiword edits report each problem and roll back valid changes in the same request")
private func rejectInvalidTallyCommands() async throws {
    try await withTallyCommands { bot in
        let invalid = try await #require(throws: CommandInputError.self) {
            try await bot.create("bad name", words: "bean,BEAN", reaction: "coffee")
        }
        #expect(invalid.description.contains("tally name"))
        #expect(invalid.description.contains("duplicate"))
        #expect(invalid.description.contains("emoji"))
        await #expect(throws: CommandInputError.self) { try await bot.create("blank", words: ",  ,\t,,") }
        await #expect(throws: CommandInputError.self) { try await bot.create(" JS ") }
        try await bot.create("coffee", words: "Bean, Dark Roast")
        let addition = try await #require(throws: CommandInputError.self) {
            try await bot.message("words-add", tally: "Coffee", options: [
                "words": .string("latte, dArK\n Roast, \(String(repeating: "x", count: 101)), LATTE"), "match": .string("substring"),
            ])
        }
        for text in ["dArK Roast", "100", "LATTE"] { #expect(addition.description.contains(text)) }
        let removal = try await #require(throws: CommandInputError.self) {
            try await bot.message("words-remove", tally: "coffee", options: ["words": .string("Bean, absent, missing")])
        }
        #expect(removal.description.contains("absent") && removal.description.contains("missing"))
        await #expect(throws: CommandInputError.self) {
            try await bot.message("words-remove", tally: "coffee", options: ["words": .string("Bean, Dark Roast")])
        }
        await #expect(throws: CommandInputError.self) {
            try await bot.message("reaction", tally: "coffee", options: ["reaction": .string("🇧🇧")])
        }
        await #expect(throws: CommandInputError.self) {
            try await bot.message("header", tally: "coffee", options: ["text": .string(String(repeating: "é", count: 201))])
        }
        let tallies = try await bot.store.tallies(for: 1)
        #expect(tallies.all.map(\.name) == ["js", "coffee"])
        let tally = try #require(tallies.all.last)
        #expect(tally.words.map(\.text) == ["Bean", "Dark Roast"])
        #expect(tally.words.allSatisfy { $0.mode == .word })
        #expect(tally.reaction.stored == "☕" && tally.header.isEmpty)
    }
}

@Test("Cooldown commands support both off forms and exactly one week")
private func tallyCooldownCommands() async throws {
    try await withTallyCommands { bot in
        for (value, seconds) in [("1h30m", 5_400), (" OFF ", 0), ("2h", 7_200), ("0", 0), ("1w", 604_800)] {
            try await bot.message("cooldown", tally: "js", options: ["duration": .string(value)])
            #expect(try await bot.store.tallies(for: 1).all.first?.cooldownSeconds == seconds)
        }
        for invalid in ["7d1s", "forever"] {
            await #expect(throws: CommandInputError.self) {
                try await bot.message("cooldown", tally: "js", options: ["duration": .string(invalid)])
            }
            #expect(try await bot.store.tallies(for: 1).all.first?.cooldownSeconds == 604_800)
        }
    }
}

@Test("Concurrent word commands each apply to the latest stored tally")
private func concurrentTallyCommands() async throws {
    try await withTallyCommands { bot in
        try await withThrowingTaskGroup(of: Void.self) { group in
            for number in 1...8 {
                group.addTask {
                    try await bot.message("words-add", tally: "js", options: ["words": .string("term\(number)")])
                }
            }
            try await group.waitForAll()
        }
        let words = try #require(try await bot.store.tallies(for: 1).all.first?.words)
        #expect(Set(words.map(\.text)) == Set(["js"] + (1...8).map { "term\($0)" }))
    }
}

@Test("Guild limits, word limits and private file fallback preserve every listed word")
private func fullTallyCommands() async throws {
    try await withTallyCommands { bot in
        let words = (0..<50).map { String(repeating: "é", count: 98) + String(format: "%02d", $0) }
        try await bot.create(String(repeating: "n", count: 32), words: words.joined(separator: ","))
        await #expect(throws: CommandInputError.self) {
            try await bot.message("words-add", tally: String(repeating: "n", count: 32), options: ["words": .string("extra")])
        }
        await #expect(throws: CommandInputError.self) { try await bot.create(String(repeating: "n", count: 33)) }
        for number in 1...23 { try await bot.create("t\(number)") }
        let overflow = try await #require(throws: CommandInputError.self) { try await bot.create("t24") }
        #expect(overflow.description.contains("25"))
        #expect(try await bot.store.tallies(for: 1).all.count == 25)
        let list = try await bot.message("list")
        let file = try #require(list.attachment)
        #expect(file.filename == "tallies.txt")
        let text = try #require(String(data: file.data, encoding: .utf8))
        #expect(text.contains(words.joined(separator: ", ")))
        #expect(text.contains("js (substring)") && text.contains("t23"))
    }
}

@Test("Tally and leaderboard autocomplete find only names in the interaction guild")
private func tallyNameSuggestions() async throws {
    try await withTallyCommands { first in
        try await first.create("mocha")
        try await first.create("iced-mocha")
        try await first.store.observe(2)
        let second = TallyInteractions(store: first.store, guildID: 2)
        try await second.create("other-mocha")
        let expected = ["iced-mocha", "mocha"].map { CommandChoice(name: $0, value: $0) }
        for command in ["words-add", "words-remove", "reaction", "header", "cooldown", "skip-urls", "delete", "reset", "leaderboard"] {
            let suggestions = try await first.send(command, tally: " OCH ", focused: "tally")
            #expect(suggestions == .autocomplete(expected))
        }
        #expect(try await second.send("leaderboard", tally: "other", focused: "tally") == .autocomplete([
            CommandChoice(name: "other-mocha", value: "other-mocha"),
        ]))
        #expect(try await first.send("delete", tally: "other", focused: "tally") == .autocomplete([]))
        for command in ["header", "reset", "delete", "leaderboard"] {
            let missing = try await #require(throws: CommandInputError.self) {
                try await first.send(command, tally: " OTHER-mocha ")
            }
            #expect(missing.description.contains("/cia-admin tally list"))
        }
        #expect(try await first.store.tallies(for: 1).all.count == 3)
    }
}

@Test("Public standings rank ties and keep reset and deletion distinct after reopening the store")
private func tallyStandingsAndRemoval() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    let start = Date(timeIntervalSince1970: 1_750_000_000)
    try await database.withStore { store in
        try await store.observe(3)
        let bot = TallyInteractions(store: store, guildID: 3)
        try await bot.create("coffee")
        #expect(try await bot.message("leaderboard", tally: " COFFEE ").content == "coffee leaderboard\nNobody yet.")
        try await bot.message("header", tally: "coffee", options: ["text": .string("  **Standings** @here")])
        for (user, time) in [(10, 2), (20, 0), (2, 2), (30, 0), (30, 1)] {
            try await store.recordMatch("coffee", for: 3, originalAuthorID: UInt64(user), at: start.addingTimeInterval(Double(time)))
        }
        let board = try await bot.message("leaderboard", tally: " Coffee ")
        #expect(board.content == "**Standings** @here\n1. <@30> · 2\n2. <@20> · 1\n3. <@2> · 1\n4. <@10> · 1")
        try await bot.message("reset", tally: "coffee")
    }
    try await database.withStore { store in
        let bot = TallyInteractions(store: store, guildID: 3)
        #expect(try await bot.message("leaderboard", tally: "coffee").content == "**Standings** @here\nNobody yet.")
        try await store.recordMatch("coffee", for: 3, originalAuthorID: 10, at: start)
        try await bot.message("delete", tally: "coffee")
        await #expect(throws: CommandInputError.self) { try await bot.send("leaderboard", tally: "coffee") }
        try await bot.create("coffee")
        #expect(try await bot.message("leaderboard", tally: "coffee").content == "coffee leaderboard\nNobody yet.")
        try await bot.message("delete", tally: "coffee")
        try await bot.message("delete", tally: "js")
        #expect(try await bot.message("list").content == "No tallies yet.")
    }
}

@Test("Competing tally edits skip existing terms and enforce the cap without changing counts")
private func tallyWordSkips() async throws {
    try await withTallyCommands { bot in
        try await bot.create("full", words: (1...49).map { "w\($0)" }.joined(separator: ","))
        _ = try await bot.store.recordMatch("full", for: 1, originalAuthorID: 21, at: Date())
        let replies = await withTaskGroup(of: String.self, returning: [String].self) { group in
            for last in ["new", "another"] {
                group.addTask {
                    do {
                        return try await bot.message("words-add", tally: "full", options: [
                            "words": .string("W1,\(last)"), "match": .string("substring"),
                        ]).content
                    } catch { return String(describing: error) }
                }
            }
            var all: [String] = []
            for await answer in group { all.append(answer) }
            return all
        }
        #expect(replies.filter { $0.contains("50 total") && $0.contains("Already listed: W1") }.count == 1)
        #expect(replies.filter { $0.contains("at most 50") }.count == 1)
        let saved = try #require(try await bot.store.tallies(for: 1).all.last)
        #expect(saved.words.count == 50 && saved.words.last?.mode == .substring)
        await #expect(throws: CommandInputError.self) {
            try await bot.message("words-add", tally: "full", options: ["words": .string("W1,w2")])
        }
        #expect(try await bot.message("leaderboard", tally: "full").content.contains("<@21>"))
    }
}

@Test("Direct exclusions do not consume the optional thirty-candidate role budget")
private func filteredLeaderboardBudget() async throws {
    try await withTallyCommands { bot in
        for id in 1...55 { _ = try await bot.store.recordMatch("js", for: 1, originalAuthorID: UInt64(id), at: Date(timeIntervalSince1970: 1000)) }
        try await bot.store.updateSettings(for: 1) {
            $0.exclusions = (2...21).map { Exclusion(target: .user(UInt64($0)), features: [.tallies]) }
                + [Exclusion(target: .role(99), features: [.tallies])]
        }
        let candidates = try await bot.store.rankedCandidates("js", for: 1, excluding: Array(2...21))
        #expect(candidates.entries.map(\.userID) == [1] + Array(22...50))
        let export = try await bot.store.activityData(for: 1, includeDossiers: false, now: Date())
        #expect(export.tallies?["js"]?.count == 55)
        let request = try CommandDefinitions().request(guildID: 1, root: "cia", path: ["leaderboard"], options: ["tally": .string("js")])
        let sparse = try await TallyCommands.handle(request, store: bot.store, memberRoles: { id in id < 50 ? [99] : [] })
        guard case .message(let body) = sparse else { Issue.record("Expected standings"); return }
        #expect(body.content == "Biggest JS enjoyers\n1. <@50> · 1")
        let visible = try await TallyCommands.handle(request, store: bot.store, memberRoles: { _ in [] })
        guard case .message(let restored) = visible else { Issue.record("Expected standings"); return }
        #expect(restored.content.contains("1. <@1> · 1") && restored.content.contains("10. <@30> · 1"))
    }
}

@Test("Topic edits retain thresholds, allow the final word to be removed and refuse an empty tally")
private func tallyTopicCommands() async throws {
    try await withTallyCommands { bot in
        let created = try await bot.message("create", options: ["name": .string("pets"), "reaction": .string("🐈"),
            "topic": .string(" Cat,Cat,cat,dark  coat")])
        #expect(created.content.contains("by its words only"))
        _ = try await bot.message("topic", tally: "pets", options: ["threshold": .integer(100)])
        await #expect(throws: CommandInputError.self) { try await bot.message("topic", tally: "pets") }
        await #expect(throws: CommandInputError.self) { try await bot.message("topic", tally: "pets", options: ["examples": .string(", ")]) }
        _ = try await bot.message("words-add", tally: "pets", options: ["words": .string("kitten")])
        _ = try await bot.message("words-remove", tally: "pets", options: ["words": .string("kitten")])
        #expect(try await bot.message("list").content.contains("pets · 🐈 · topic: Cat, cat, dark coat (100%)"))
        _ = try await bot.message("words-add", tally: "pets", options: ["words": .string("dog")])
        _ = try await bot.message("topic", tally: "pets")
        let saved = try #require(try await bot.store.tallies(for: 1).all.last)
        #expect(saved.topic.isEmpty && saved.topicThreshold == 100)
    }
}

@Test("Tally diagnostics rank every topic by raw score and preserve keyword spelling")
private func tallyTestCommands() async throws {
    try await withTallyCommands { bot in
        for (name, topic) in [("first", "high"),("second", "low")] {
            _ = try await bot.message("create", options: ["name": .string(name), "reaction": .string("🐈"), "topic": .string(topic)])
        }
        let dispatch = CommandDispatch(commandName: "fbi", store: bot.store, topicModel: TopicScoring(state: { .ready }) { _, examples in
            examples.map { $0 == "high" ? 0.351 : ($0 == "low" ? 0.346 : 0) }
        })
        func diagnose(_ text: String) async throws -> CommandMessage {
            let request = try dispatch.definitions.request(guildID: 1, root: "fbi-admin", path: ["tally", "test"], options: ["text": .string(text)])
            guard case let .message(message) = try await dispatch.handle(request) else { throw CommandInputError("Expected message") }
            return message
        }
        let report = try await diagnose("Feline cat Dog sheep horse zebra")
        #expect(report.content == "Keywords: Feline, cat, Dog, sheep, horse\nfirst: 35% (threshold 35%) · counts\nsecond: 35% (threshold 35%) · below threshold")
        #expect(report.ephemeral && !report.mentionsAllowed)
        #expect(try await diagnose("CAT").content == "Keywords: CAT\nToo short to score.")
        #expect(try await diagnose("a the").content.hasPrefix("No keywords."))
    }
}
