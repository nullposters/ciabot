import Foundation

package struct CommandDispatch: Sendable {
    package let definitions: CommandDefinitions
    private let store: GuildStore

    package init(commandName: String, store: GuildStore) {
        definitions = CommandDefinitions(commandName: commandName)
        self.store = store
    }

    package func handle(
        _ request: CommandRequest, now: Date = Date(), stickers: [CommandSticker] = []
    ) async throws -> CommandResponse {
        // An interaction can arrive while the first guild-create event is still being handled.
        try await store.observe(request.guildID)
        do {
            switch request.root {
            case .status, .admin:
                return try await AdminCommands.handle(request, store: store, now: now, stickers: stickers)
            case .tally, .leaderboard:
                return try await TallyCommands.handle(request, store: store)
            }
        } catch let error as CommandInputError {
            return request.focused == nil ? .failure(error.description) : .suggestions([])
        }
    }
}
