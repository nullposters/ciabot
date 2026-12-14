import Foundation

package struct CommandDispatch: Sendable {
    package let definitions: CommandDefinitions
    private let store: GuildStore
    private let topicModel: TopicScoring
    private let raadsURL: String

    package init(commandName: String, store: GuildStore, topicModel: TopicScoring = .off, raadsURL: String = "") {
        definitions = CommandDefinitions(commandName: commandName)
        self.store = store
        self.topicModel = topicModel
        self.raadsURL = raadsURL
    }

    package func handle(
        _ request: CommandRequest, now: Date = Date(), stickers: [CommandSticker] = [],
        dossierMember: DossierCommandMember? = nil, caller: UInt64? = nil,
        deferBoard: @Sendable () async throws -> Void = {},
        memberRoles: @Sendable (UInt64) async -> Set<UInt64>? = { _ in nil }
    ) async throws -> CommandResponse {
        // An interaction can arrive while the first guild-create event is still being handled.
        try await store.observe(request.guildID)
        do {
            if request.root == .general, request.path.first == "dossier" {
                return try await DossierCommands.handle(request, member: dossierMember, store: store, now: now,
                                                        model: topicModel, memberRoles: memberRoles)
            }
            if request.root == .general, request.path.first == "raads" {
                return try await RaadsCommands.handle(request, caller: caller, store: store, link: raadsURL)
            }
            if request.isTallyManagement || request.isLeaderboard {
                return try await TallyCommands.handle(request, store: store, topicModel: topicModel, deferBoard: deferBoard, memberRoles: memberRoles)
            }
            return try await AdminCommands.handle(request, store: store, now: now, stickers: stickers, topicModel: topicModel)
        } catch let error as CommandInputError {
            return request.focused == nil ? .failure(error.description) : .suggestions([])
        }
    }
}
