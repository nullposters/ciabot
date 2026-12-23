import CIABotCore
import DiscordBM
import Foundation

actor DiscordCommands {
    enum RegistrationError: Error { case failed }

    static let uncertainWriteReply = "The change may have been saved. Check the current state before retrying."
    static let uncertainObservationReply = "Could not verify server settings. Please try again later."

    private let client: any DiscordClient
    private let dispatch: CommandDispatch
    private let transfer: SettingsTransfer
    private let devGuildID: UInt64?
    private let syncPush: @Sendable (UInt64, Date) async throws -> Bool
    private let diagnostic: @Sendable (String) -> Void
    private var checkedGuilds: Set<UInt64> = []

    init(
        client: any DiscordClient, settings: StartupSettings, store: GuildStore, topicModel: TopicScoring = .off,
        download: @escaping SettingsTransfer.Download = AttachmentDownload.read,
        syncPush: @escaping @Sendable (UInt64, Date) async throws -> Bool = { _, _ in false },
        diagnostic: @escaping @Sendable (String) -> Void = { FileHandle.standardError.write(Data(($0 + "\n").utf8)) }
    ) {
        self.client = client
        transfer = SettingsTransfer(client: client, store: store, download: download, diagnostic: diagnostic)
        dispatch = CommandDispatch(commandName: settings.commandName, store: store, topicModel: topicModel, raadsURL: settings.raadsURL)
        devGuildID = settings.devGuildID
        self.syncPush = syncPush
        self.diagnostic = diagnostic
    }

    /// Register the entire tree at startup. A bulk overwrite also removes previously configured names.
    func register() async throws {
        let commands = dispatch.definitions.roots.map { root in
            Payloads.ApplicationCommandCreate(
                name: root.name, description: root.description, options: Self.options(for: root),
                default_member_permissions: root.requiresManageMessages ? [.manageMessages] : nil,
                type: .chatInput, contexts: devGuildID == nil && root.guildOnly ? [.guild] : nil
            )
        }
        do {
            if let devGuildID {
                try await client.bulkSetGuildApplicationCommands(guildId: .init(String(devGuildID)), payload: commands).guardSuccess()
            } else {
                try await client.bulkSetApplicationCommands(payload: commands).guardSuccess()
            }
        } catch {
            report("Register slash commands", guildID: devGuildID, error: error)
            throw RegistrationError.failed
        }
    }

    /// Call for both ready and joined guilds. Reserve the ID before awaiting the list request.
    func observeGuild(_ id: UInt64) async {
        guard devGuildID == nil, checkedGuilds.insert(id).inserted else { return }
        let guild = GuildSnowflake(String(id))
        do {
            let commands = try await client.listGuildApplicationCommands(guildId: guild).decode()
            if !commands.isEmpty {
                try await client.bulkSetGuildApplicationCommands(guildId: guild, payload: []).guardSuccess()
            }
        } catch {
            checkedGuilds.remove(id)
            report("Clean up guild commands", guildID: id, error: error)
        }
    }

    func handle(_ interaction: Interaction, sync: DiscordSync? = nil) async {
        if interaction.type == .messageComponent {
            await transfer.handle(interaction, sync: sync)
            return
        }
        let autocomplete = interaction.type == .applicationCommandAutocomplete
        guard autocomplete || interaction.type == .applicationCommand else { return }
        let guildID = interaction.guild_id.flatMap { UInt64($0.rawValue) }
        let response: CommandResponse
        var deferred = false
        let boardAcknowledgement = BoardAcknowledgement()
        do {
            let request = try request(from: interaction, guildID: guildID, autocomplete: autocomplete)
            let dossier = request.root == .general && request.path.first == "dossier"
            let sharedDossier = dossier && request.boolean("share") == true
            let holdSharedDossier = sharedDossier ? await sync?.mayNeedReplay(guild: request.guildID) == true : false
            // Even read-only commands wait for guild observation. Leaderboard visibility
            // depends on whether the tally exists, so its acknowledgement stays separate.
            if !autocomplete, !request.isLeaderboard {
                do {
                    try await client.createInteractionResponse(
                        id: interaction.id, token: interaction.token,
                        payload: .deferredChannelMessageWithSource(isEphemeral: !sharedDossier || holdSharedDossier)
                    ).guardSuccess()
                    deferred = true
                } catch {
                    report("Acknowledge command", guildID: guildID, error: error)
                    return
                }
            }
            if deferred, request.root == .admin, request.path == ["export"] || request.path == ["import"] {
                await transfer.handle(interaction, request: request, sync: sync)
                return
            }
            if holdSharedDossier {
                throw CommandInputError(DiscordSync.replayPendingReply)
            }
            if Self.readsSensitiveSyncState(request), await sync?.isReplayPending(guild: request.guildID) == true {
                throw CommandInputError(DiscordSync.replayPendingReply)
            }
            var stickers: [CommandSticker] = []
            if request.root == .admin, request.path == ["embeds", "sticker"], request.string("sticker") != nil {
                let available = try await client.listGuildStickers(guildId: .init(String(request.guildID))).decode()
                stickers = try available.map { sticker in
                    guard let id = UInt64(sticker.id.rawValue) else { throw AdapterError.invalidSticker }
                    return CommandSticker(id: id, name: sticker.name)
                }
            }
            let member = dossier ? Self.dossierMember(for: request, interaction: interaction) : nil
            let caller = (interaction.member?.user ?? interaction.user).flatMap { UInt64($0.id.rawValue) }
            if Self.changesSyncState(request) { try await sync?.waitForCapture(guild: request.guildID) }
            response = try await dispatch.handle(request, stickers: stickers, dossierMember: member, caller: caller,
                                                syncPush: { [syncPush, id = interaction.id] guild in
                guard let createdAt = id.parse()?.date else { throw CommandInputError("Invalid interaction ID.") }
                return try await syncPush(guild, createdAt)
            }, deferBoard: { [client] in
                try await boardAcknowledgement.send(client: client, interaction: interaction)
            }, memberRoles: { user in await self.roles(of: user, guild: request.guildID) })
        } catch AdapterError.acknowledgement {
            diagnostic("Acknowledge leaderboard failed.")
            return
        } catch let error as CommandInputError {
            response = autocomplete ? .suggestions([]) : .failure(error.description)
        } catch GuildStore.StoreError.uncertainObservation {
            diagnostic("Could not confirm server settings before handling a slash command.")
            response = autocomplete ? .suggestions([]) : .failure(Self.uncertainObservationReply)
        } catch GuildStore.StoreError.uncertainWrite {
            diagnostic("Could not confirm a slash command write.")
            response = autocomplete ? .suggestions([]) : .failure(Self.uncertainWriteReply)
        } catch {
            report("Handle slash command", guildID: guildID, error: error)
            response = autocomplete ? .suggestions([]) : .failure()
        }
        if await boardAcknowledgement.sent { deferred = true }
        do {
            try await send(response, to: interaction, deferred: deferred)
        } catch {
            // A transport failure may have occurred after Discord accepted the callback.
            report("Send interaction response", guildID: guildID, error: error)
        }
    }

    private static func readsSensitiveSyncState(_ request: CommandRequest) -> Bool {
        guard request.root == .general else { return false }
        switch request.path {
        case ["status"], ["dossier", "view"], ["raads", "view"], ["raads", "leaderboard"]: return true
        default: return false
        }
    }

    private static func changesSyncState(_ request: CommandRequest) -> Bool {
        guard request.focused == nil else { return false }
        switch request.root {
        case .general:
            switch request.path {
            case ["dossier", "enlist"], ["dossier", "forget"], ["raads", "set"], ["raads", "forget"]: return true
            default: return false
            }
        case .admin:
            switch request.path {
            case ["import"], ["export"], ["dossiers", "interests"], ["sync", "push"], ["tally", "test"]: return false
            default: return request.path.last != "list"
            }
        }
    }

    private enum AdapterError: Error { case invalidSticker, acknowledgement, invalidMember }

    private actor BoardAcknowledgement {
        var sent = false
        func send(client: any DiscordClient, interaction: Interaction) async throws {
            do {
                try await client.createInteractionResponse(id: interaction.id, token: interaction.token,
                    payload: .deferredChannelMessageWithSource(isEphemeral: false)).guardSuccess()
                sent = true
            } catch { throw AdapterError.acknowledgement }
        }
    }

    private func roles(of user: UInt64, guild: UInt64) async -> Set<UInt64>? {
        do {
            let response = try await client.getGuildMember(guildId: .init(String(guild)), userId: .init(String(user)))
            if response.httpResponse.status.code == 404, (try? response.httpResponse.decodeJSONError())?.code == .unknownMember {
                return []
            }
            let member = try response.decode()
            return try Set(member.roles.map {
                guard let id = UInt64($0.rawValue) else { throw AdapterError.invalidMember }
                return id
            })
        } catch {
            report("Resolve member roles", guildID: guild, error: error)
            return nil
        }
    }

    private static func dossierMember(for request: CommandRequest, interaction: Interaction) -> DossierCommandMember? {
        guard let caller = interaction.member?.user ?? interaction.user, let callerID = UInt64(caller.id.rawValue),
              case let .applicationCommand(command) = interaction.data else { return nil }
        let subject = request.user("agent") ?? callerID
        let id = UserSnowflake(String(subject))
        let user = subject == callerID ? caller : command.resolved?.users?[id]
        let member = command.resolved?.members?[id]
        let nick = subject == callerID ? interaction.member?.nick : member?.nick
        let roles = subject == callerID ? interaction.member?.roles : member?.roles
        let ids = roles.flatMap { raw -> Set<UInt64>? in
            let parsed = raw.compactMap { UInt64($0.rawValue) }
            return parsed.count == raw.count ? Set(parsed) : nil
        }
        guard let name = nick ?? user?.global_name ?? user?.username else { return nil }
        return DossierCommandMember(caller: callerID, subject: subject, displayName: name, roles: ids)
    }

    private func report(_ operation: String, guildID: UInt64?, error: any Error) {
        let scope = guildID.map { " for guild \($0)" } ?? ""
        // Discord HTTP errors may include a callback URL or a response body containing credentials.
        if case DiscordHTTPError.badStatusCode(let response) = error {
            diagnostic("\(operation) failed\(scope) (HTTP \(response.status.code)).")
        } else {
            diagnostic("\(operation) failed\(scope).")
        }
    }

    private static func options(for root: CommandRootDefinition) -> [ApplicationCommand.Option] {
        var result: [ApplicationCommand.Option] = []
        var emittedGroups: Set<String> = []
        for route in root.routes {
            guard let first = route.path.first else { continue }
            if let description = root.groupDescriptions[first] {
                guard emittedGroups.insert(first).inserted else { continue }
                let members = root.routes.filter { $0.path.first == first }
                result.append(.init(type: .subCommandGroup, name: first, description: description, options: members.map(subcommand)))
            } else {
                result.append(subcommand(route))
            }
        }
        return result
    }

    private static func subcommand(_ route: CommandRoute) -> ApplicationCommand.Option {
        .init(type: .subCommand, name: route.path.last!, description: route.description,
              options: route.options.isEmpty ? nil : route.options.map(option))
    }

    private static func option(_ field: CommandOptionDefinition) -> ApplicationCommand.Option {
        let type: ApplicationCommand.Option.Kind = switch field.kind {
        case .string: .string
        case .integer: .integer
        case .number: .number
        case .boolean: .boolean
        case .user: .user
        case .mentionable: .mentionable
        case .attachment: .attachment
        case .channel: .channel
        }
        return .init(
            type: type, name: field.name, description: field.description, required: field.required,
            choices: field.choices.isEmpty ? nil : field.choices.map { .init(name: $0.name, value: .string($0.value)) },
            channel_types: field.channelTypes.isEmpty ? nil : field.channelTypes.compactMap { .init(rawValue: $0) },
            min_value: field.minValue.map(IntOrDouble.int), max_value: field.maxValue.map(IntOrDouble.int),
            max_length: field.maxLength, autocomplete: field.autocomplete ? true : nil
        )
    }

    private func request(from interaction: Interaction, guildID: UInt64?, autocomplete: Bool) throws -> CommandRequest {
        let malformed = CommandInputError("Discord sent an invalid command. Try selecting it again.")
        // DiscordBM models this field with Interaction.Kind, while the wire value is an application command type.
        guard case let .applicationCommand(command) = interaction.data,
              command.type.rawValue == ApplicationCommand.Kind.chatInput.rawValue else { throw malformed }
        var fields = command.options ?? []
        var path: [String] = []
        if let group = fields.first, group.type == .subCommandGroup {
            guard fields.count == 1, let members = group.options, members.count == 1,
                  members[0].type == .subCommand else { throw malformed }
            path.append(group.name)
            fields = members
        }
        if let sub = fields.first, sub.type == .subCommand {
            guard fields.count == 1 else { throw malformed }
            path.append(sub.name)
            fields = sub.options ?? []
        }
        var options: [String: CommandValue] = [:]
        var focused: String?
        for field in fields {
            guard options[field.name] == nil, field.options == nil else { throw malformed }
            if field.focused == true {
                guard focused == nil else { throw malformed }
                focused = field.name
            }
            switch (field.type, field.value) {
            case (.string, .string(let value)): options[field.name] = .string(value)
            case (.integer, .int(let value)): options[field.name] = .integer(value)
            case (.number, .int(let value)): options[field.name] = .number(Double(value))
            case (.number, .double(let value)): options[field.name] = .number(value)
            case (.boolean, .bool(let value)): options[field.name] = .boolean(value)
            case (.user, .string(let raw)):
                guard let id = UInt64(raw) else { throw malformed }
                options[field.name] = .user(id)
            case (.attachment, .string(let raw)):
                guard let id = UInt64(raw), command.resolved?.attachments?[.init(raw)]?.id.rawValue == raw else {
                    throw CommandInputError("Choose a file to import.")
                }
                options[field.name] = .attachment(id)
            case (.mentionable, .string(let raw)):
                guard let id = UInt64(raw), id != 0 else { throw malformed }
                let user = command.resolved?.users?[.init(raw)]
                let role = command.resolved?.roles?[.init(raw)]
                switch (user?.id.rawValue, role?.id.rawValue) {
                case (raw, nil): options[field.name] = .mentionable(.user(id))
                case (nil, raw): options[field.name] = .mentionable(.role(id))
                default: throw CommandInputError("Choose a member or role from this server.")
                }
            case (.channel, .string(let raw)):
                guard let id = UInt64(raw), let channel = command.resolved?.channels?[ChannelSnowflake(raw)] else { throw malformed }
                options[field.name] = .channel(id: id, type: channel.type.rawValue)
            default: throw malformed
            }
        }
        guard autocomplete == (focused != nil) else { throw malformed }
        return try dispatch.definitions.request(guildID: guildID, root: command.name, path: path, options: options, focused: focused)
    }

    private func send(_ response: CommandResponse, to interaction: Interaction, deferred: Bool) async throws {
        switch response {
        case .autocomplete(let choices):
            let payload = Payloads.InteractionResponse.autocompleteResult(.init(choices: choices.map {
                .init(name: $0.name, value: .string($0.value))
            }))
            try await client.createInteractionResponse(id: interaction.id, token: interaction.token, payload: payload).guardSuccess()
        case .message(let message):
            let callback = MessageCallback(message)
            if deferred {
                try await client.updateOriginalInteractionResponse(
                    appId: interaction.application_id, token: interaction.token, payload: callback.edit
                ).guardSuccess()
            } else {
                let endpoint = APIEndpoint.createInteractionResponse(interactionId: interaction.id, interactionToken: interaction.token)
                let sent: DiscordHTTPResponse = try await client.sendMultipart(request: .init(to: endpoint), payload: callback)
                try sent.guardSuccess()
            }
        }
    }
}

/// DiscordBM 1.16.2's interaction message encoder writes `allowedMentions`. Discord requires `allowed_mentions`.
private struct MessageCallback: MultipartEncodable, ValidatablePayload {
    private struct Body: Encodable, Sendable {
        let content: String
        let allowed_mentions = Payloads.AllowedMentions(parse: [], replied_user: false)
        let flags: IntBitField<DiscordChannel.Message.Flag>?
        let attachments: [Payloads.Attachment]?
    }

    private enum CodingKeys: CodingKey { case type, data }
    private let type = Payloads.InteractionResponse.Kind.channelMessageWithSource
    private let data: Body
    let files: [RawFile]?

    init(_ message: CommandMessage) {
        data = Body(content: message.content, flags: message.ephemeral ? [.ephemeral] : nil,
                    attachments: message.attachment.map { [.init(index: 0, filename: $0.filename)] })
        files = message.attachment.map { [RawFile(data: .init(bytes: $0.data), filename: $0.filename)] }
    }

    var edit: Payloads.EditWebhookMessage {
        .init(content: data.content, allowed_mentions: data.allowed_mentions, files: files, attachments: data.attachments)
    }

    func validate() -> [ValidationFailure] {
        return Payloads.InteractionResponse.Message(content: data.content, allowedMentions: data.allowed_mentions,
            flags: data.flags, attachments: data.attachments, files: files).validate()
    }
}
