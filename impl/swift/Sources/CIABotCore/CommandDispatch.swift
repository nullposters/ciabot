import Foundation

package struct CommandDispatch: Sendable {
    package let definitions: CommandDefinitions
    private let store: GuildStore
    private let topicModel: TopicScoring
    private let raadsURL: String

    private let syncPush: @Sendable (UInt64) async throws -> Bool

    package init(commandName: String, store: GuildStore, topicModel: TopicScoring = .off, raadsURL: String = "",
                 syncPush: @escaping @Sendable (UInt64) async throws -> Bool = { _ in false }) {
        definitions = CommandDefinitions(commandName: commandName)
        self.store = store
        self.topicModel = topicModel
        self.raadsURL = raadsURL
        self.syncPush = syncPush
    }

    package func handle(
        _ request: CommandRequest, now: Date = Date(), stickers: [CommandSticker] = [],
        dossierMember: DossierCommandMember? = nil, caller: UInt64? = nil,
        deferBoard: @Sendable () async throws -> Void = {},
        memberRoles: @Sendable (UInt64) async -> Set<UInt64>? = { _ in nil }
    ) async throws -> CommandResponse {
        if request.root == .admin, request.path == ["sync", "push"] {
            do {
                guard try await syncPush(request.guildID) else {
                    return .failure("Sync isn't set up for this server.")
                }
                return .reply("Sent this bot's settings and data to the other bots. Every bot will match this one once it reads them.", for: request)
            } catch let error as TransferError {
                return .failure(error.description)
            } catch let error as ActivityDataFile.Invalid {
                return .failure(error.description)
            }
        }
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
