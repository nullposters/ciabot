import Foundation
import Testing

@testable import CIABotCore

@Test("Dispatch observes new guilds and routes renamed roots, admin changes, suggestions and public standings")
private func dispatchCommandRoots() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        let dispatch = CommandDispatch(commandName: "agency", store: store)
        func request(
            _ root: String, _ path: [String], _ options: [String: CommandValue] = [:], focused: String? = nil
        ) throws -> CommandRequest {
            try dispatch.definitions.request(guildID: 8, root: root, path: path, options: options, focused: focused)
        }
        let now = Date(timeIntervalSince1970: 1_750_000_000)
        let status = try request("agency", ["status"])
        let first = try await dispatch.handle(status, now: now)
        guard case .message(let body) = first else { Issue.record("Expected a status reply"); return }
        #expect(body.content.contains("watching") && body.content.contains("tallies 1"))
        #expect(body.ephemeral && !body.mentionsAllowed)
        _ = try await dispatch.handle(request("agency-admin", ["pause"], ["duration": .string("1h")]), now: now)
        #expect(try await store.settings(for: 8).pausedUntil == now.addingTimeInterval(3600))
        let add = try request("agency-admin", ["tally", "create"], ["name": .string("tea"), "reaction": .string("🍵"), "words": .string("tea")])
        _ = try await dispatch.handle(add)
        let completion = try request("agency-admin", ["tally", "delete"], ["tally": .string("TE")], focused: "tally")
        #expect(try await dispatch.handle(completion) == .autocomplete([CommandChoice(name: "tea", value: "tea")]))
        let sticker = try request("agency-admin", ["embeds", "sticker"], ["sticker": .string("cat")], focused: "sticker")
        #expect(try await dispatch.handle(sticker, stickers: [CommandSticker(id: 12, name: "Cat")]) ==
            .autocomplete([CommandChoice(name: "Cat", value: "12")]))
        let board = try request("agency", ["leaderboard"], ["tally": .string("tea")])
        #expect(try await dispatch.handle(board) == .reply("tea leaderboard\nNobody yet.", for: board))
        let absent = try request("agency", ["leaderboard"], ["tally": .string("unknown")])
        guard case .message(let error) = try await dispatch.handle(absent) else {
            Issue.record("Expected an error reply"); return
        }
        #expect(error.ephemeral && !error.mentionsAllowed && error.content.contains("/agency-admin tally list"))
        try await store.close()
        await #expect(throws: GuildStore.StoreError.closed) { try await dispatch.handle(status) }
    }
}
