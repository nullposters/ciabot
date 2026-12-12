import Foundation
import Testing
@testable import CIABotCore

private struct BulkFixture: Decodable {
    let max_words: Int
    let cases: [Row]
    struct Row: Decodable, CustomTestStringConvertible {
        let name: String
        var testDescription: String { name }
        let words: [MatchTerm]?
        let input: String
        let match: MatchMode?
        let fill: Int?
        let want: Expected
    }
    struct Expected: Decodable {
        let words: [MatchTerm]?
        let count: Int?
        let added, already_listed, repeated, too_long, cut: Int
        let last: String?
    }
}

@Test(arguments: try SharedFixtures.load("bulk_words.json", as: BulkFixture.self).cases)
private func bulkTriggerWords(row: BulkFixture.Row) throws {
    let maxWords = try SharedFixtures.load("bulk_words.json", as: BulkFixture.self).max_words
    #expect(GuildSettings.maxWords == maxWords)
    let current = (row.words ?? []) + (0..<(row.fill ?? 0)).map { MatchTerm(text: "w\($0)") }
    let edit = try BulkWords.edit(current, input: row.input, mode: row.match ?? .word)
    if let words = row.want.words {
        #expect(edit.words.map(\.text) == words.map(\.text), "\(row.name)")
        #expect(edit.words.map(\.mode) == words.map(\.mode), "\(row.name)")
    }
    #expect(edit.words.count == row.want.count ?? row.want.words?.count, "\(row.name)")
    #expect(edit.added == row.want.added && edit.last == row.want.last, "\(row.name)")
    #expect(edit.alreadyListed == row.want.already_listed && edit.repeated == row.want.repeated, "\(row.name)")
    #expect(edit.tooLong == row.want.too_long && edit.cut == row.want.cut, "\(row.name)")
}

@Test private func bulkTriggerWordsUnicodeBoundaries() throws {
    let hundred = String(repeating: "e\u{301}", count: 50)
    let edit = try BulkWords.edit([], input: "\(hundred),\(hundred)é")
    #expect(edit.added == 1 && edit.tooLong == 1)
    let input = String(repeating: "e\u{301}", count: 3000)
    #expect(try BulkWords.edit([], input: input).tooLong == 1)
    #expect(throws: CommandInputError.self) { try BulkWords.edit([], input: input + "a") }
}

@Test private func bulkTriggerWordsSingleAddAndReopen() async throws {
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    try await db.withStore { store in
        try await store.observe(75)
        try await store.updateSettings(for: 75) { $0.words = (0..<999).map { MatchTerm(text: "w\($0)") } }
        let commands = CommandDefinitions(commandName: "agency")
        func add(_ text: String) async throws {
            let req = try commands.request(guildID: 75, root: "agency-admin", path: ["words", "add"],
                                           options: ["text": .string(text)])
            _ = try await AdminCommands.handle(req, store: store, now: Date(), stickers: [])
        }
        try await add("last")
        await #expect(throws: CommandInputError.self) { try await add("extra") }
    }
    try await db.withStore { store in
        let words = try await store.observe(75).words
        #expect(words.count == 1000 && words.last?.text == "last")
    }
}
