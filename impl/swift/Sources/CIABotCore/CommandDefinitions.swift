import Foundation

package enum CommandRootKind: Sendable { case general, admin }
package enum CommandOptionKind: Sendable { case string, integer, number, boolean, user, mentionable, channel, attachment }

package struct CommandChoice: Equatable, Sendable {
    package let name: String
    package let value: String

    package init(name: String, value: String) {
        self.name = name
        self.value = value
    }
}

package struct CommandSticker: Equatable, Sendable {
    package let id: UInt64
    package let name: String

    package init(id: UInt64, name: String) {
        self.id = id
        self.name = name
    }
}

package enum CommandValue: Equatable, Sendable {
    case string(String), integer(Int), boolean(Bool), user(UInt64), mentionable(ExclusionTarget), channel(id: UInt64, type: Int)
    case attachment(UInt64)
    case number(Double)

    var percentageHundredths: Int? {
        guard case let .number(value) = self, (0...100).contains(value),
              let decimal = Decimal(string: String(value), locale: Locale(identifier: "en_US_POSIX")) else { return nil }
        let scaled = decimal * 100
        let integer = NSDecimalNumber(decimal: scaled).intValue
        return Decimal(integer) == scaled ? integer : nil
    }
}

package struct CommandOptionDefinition: Sendable {
    package let name: String
    package let description: String
    package let kind: CommandOptionKind
    package let required: Bool
    package let autocomplete: Bool
    package let choices: [CommandChoice]
    package let minValue: Int?
    package let maxValue: Int?
    package let maxLength: Int?
    package let channelTypes: [Int]

    fileprivate init(
        _ name: String, _ description: String, _ kind: CommandOptionKind = .string,
        required: Bool = true, autocomplete: Bool = false, choices: [String] = [],
        range: ClosedRange<Int>? = nil, maxLength: Int? = nil
    ) {
        self.name = name
        self.description = description
        self.kind = kind
        self.required = required
        self.autocomplete = autocomplete
        self.choices = choices.map { CommandChoice(name: $0, value: $0) }
        minValue = range?.lowerBound
        maxValue = range?.upperBound
        self.maxLength = maxLength
        // Guild text, voice, announcement, stage, forum and media channels accept messages.
        channelTypes = kind == .channel ? [0, 2, 5, 13, 15, 16] : []
    }

    fileprivate func problem(with value: CommandValue) -> String? {
        switch (kind, value) {
        case let (.string, .string(text)):
            if let maxLength, text.unicodeScalars.count > maxLength { return "\(name) exceeds \(maxLength) characters." }
            if !choices.isEmpty && !choices.contains(where: { $0.value == text }) {
                return "Choose \(choices.map(\.name).joined(separator: " or ")) for \(name)."
            }
        case let (.integer, .integer(number)):
            if let minValue, let maxValue, !(minValue...maxValue).contains(number) {
                return "\(name) must be between \(minValue) and \(maxValue)."
            }
        case (.boolean, .boolean): break
        case (.number, .number):
            if value.percentageHundredths == nil { return "\(name) must be 0–100 with at most two decimal places." }
        case let (.attachment, .attachment(id)):
            if id == 0 { return "Choose a file to import." }
        case let (.mentionable, .mentionable(target)):
            if target.id == 0 { return "Choose a server member or role." }
        case let (.user, .user(id)):
            if id == 0 { return "Choose a valid user." }
        case let (.channel, .channel(id, type)):
            if id == 0 || !channelTypes.contains(type) { return "Choose a server channel that accepts messages outside a thread." }
        default: return "Invalid value for \(name)."
        }
        return nil
    }
}

package struct CommandRoute: Sendable {
    /// Segments after the root. An empty path invokes the root itself.
    package let path: [String]
    package let description: String
    package let options: [CommandOptionDefinition]
}

package struct CommandRootDefinition: Sendable {
    package let kind: CommandRootKind
    package let name: String
    package let description: String
    package let groupDescriptions: [String: String]
    package let routes: [CommandRoute]
    package var guildOnly: Bool { true }
    package var requiresManageMessages: Bool { kind == .admin }
}

package struct CommandDefinitions: Sendable {
    package let commandName: String
    package let roots: [CommandRootDefinition]

    package init(commandName: String = "cia") {
        self.commandName = commandName
        typealias Option = CommandOptionDefinition
        func route(_ path: String, _ description: String, _ options: Option...) -> CommandRoute {
            CommandRoute(path: path.split(separator: " ").map(String.init), description: description, options: options)
        }
        let match = Option("match", "Match a whole word or a substring", required: false, choices: ["word", "substring"])
        let trigger = Option("text", "Trigger word or phrase")
        let style = Option("text", "Redaction style")
        let channel = Option("channel", "Server channel", .channel)
        let site = Option("site", "Site whose links should be fixed")
        let user = Option("user", "Member whose messages receive the reaction", .user)
        let reaction = Option("reaction", "Unicode emoji, custom emoji, or a word in regional-indicator letters")
        let tally = Option("tally", "Tally name", autocomplete: true)
        let who = Option("who", "Server member or role", .mentionable)
        let features = Option("features", "Features to exclude", required: false,
                              choices: ExclusionFeature.allCases.map(\.rawValue) + ["everything"])
        let words = Option("words", "Comma-separated words or phrases")
        let threshold = Option("threshold", "Topic match threshold (%)", .integer, required: false, range: 1...100)
        // Text limits that apply after trimming or collapsing whitespace are checked by the handlers.
        // A raw-input cap on such fields would reject valid formatted input before it can be normalized.
        roots = [
            CommandRootDefinition(kind: .general, name: commandName, description: "View server settings, leaderboards and dossiers",
                                groupDescriptions: ["dossier": "Manage consent and read agent dossiers",
                                                    "raads": "Manage your RAADS-R score and this server's opt-in leaderboard"], routes: [
                route("status", "Show redaction, tally and embed settings"),
                route("leaderboard", "Show a tally's leaderboard", tally),
                route("dossier enlist", "Enlist to keep a dossier of your activity totals"),
                route("dossier forget", "Delete your dossier and stop recording your activity"),
                route("dossier view", "Read an enlisted agent's dossier",
                      Option("agent", "Member whose dossier to read", .user, required: false),
                      Option("share", "Share this dossier in the channel", .boolean, required: false)),
                route("raads set", "Save your score privately and remove any previous entry from this server's RAADS-R leaderboard",
                      Option("score", "Your RAADS-R total, from 0 to 240", .integer, range: RaadsCommands.scores)),
                route("raads view", "Show your saved RAADS-R score (only to you)"),
                route("raads forget", "Delete your saved RAADS-R score in this server"),
                route("raads take", "Link to a page where you can take the RAADS-R"),
                route("raads leaderboard", "View this server's RAADS-R leaderboard privately, join it or leave it",
                      Option("join", "Joining lets anyone in this server see your name and current score. Choose false to leave.",
                             .boolean, required: false)),
            ]),
            CommandRootDefinition(kind: .admin, name: commandName + "-admin", description: "Manage server settings", groupDescriptions: [
                "words": "Manage trigger words", "styles": "Manage redaction styles", "channels": "Manage channel selection",
                "tally": "Manage server tallies", "embeds": "Manage embed fixes", "reactions": "Manage reactions to members",
                "exclude": "Manage feature exclusions",
                "dossiers": "Manage the server's dossier interests",
            ], routes: [
                route("pause", "Pause redaction", Option("duration", "Duration such as 1h30m, or forever")),
                route("resume", "Resume redaction"),
                route("export", "Download this server's settings and optionally its data",
                      Option("data", "Include the server's data", .boolean, required: false),
                      Option("dossiers", "Include dossiers in the data file", .boolean, required: false)),
                route("import", "Preview changes from a settings or data file", Option("file", "Settings or data file", .attachment)),
                route("words add", "Add a trigger word or phrase", trigger, match),
                route("words add-bulk", "Add comma-separated trigger words or phrases",
                      Option("words", "Comma-separated trigger words or phrases", maxLength: 6000), match),
                route("words remove", "Remove a trigger word or phrase", trigger),
                route("words list", "List trigger words and match modes"),
                route("styles add", "Add a redaction style", style),
                route("styles remove", "Remove a redaction style", style),
                route("styles list", "List redaction styles"),
                route("set", "Update redaction and embed settings",
                      Option("base_chance", "Initial redaction chance (%)", .integer, required: false, range: 0...100),
                      Option("escalation", "Chance added per further match (%)", .integer, required: false, range: 0...100),
                      Option("max_chance", "Maximum redaction chance (%)", .integer, required: false, range: 0...100),
                      Option("random_chance", "Random redaction chance (%)", .number, required: false, range: 0...100),
                      Option("random_word_chance", "Chance for additional random words (%)", .number, required: false, range: 0...100),
                      Option("random_mode", "How to select words for random redaction", required: false, choices: ["words", "keywords"]),
                      Option("bypass_prefix", "Ignore messages starting with this prefix, or use off", required: false, maxLength: 10),
                      Option("enabled", "Enable redaction", .boolean, required: false),
                      Option("tallies", "Enable tally counting and reactions", .boolean, required: false),
                      Option("dossiers", "Enable agent dossiers", .boolean, required: false),
                      Option("reactions", "Enable personal reactions", .boolean, required: false),
                      Option("embeds", "Enable embed fixes", .boolean, required: false),
                      Option("embeds_mode", "How to deliver fixed links", required: false, choices: ["reply", "replace"]),
                      Option("tracking_mode", "Remove known tracking parameters (clean) or disguise query values on fixed links (fake)",
                             required: false, choices: ["clean", "fake"])),
                route("channels allow", "Allow redaction in a channel", channel),
                route("channels deny", "Deny redaction in a channel", channel),
                route("channels clear", "Remove a channel or clear the channel list", Option("channel", "Channel to remove", .channel, required: false)),
                route("channels list", "Show channel mode and selected channels"),
                route("channels scope", "Choose which features follow channel selection",
                      Option("covers", "Features covered by channel selection", choices: ["redaction", "everything"])),
                route("exclude add", "Exclude a member or role from features", who, features),
                route("exclude remove", "Remove feature exclusions for a member or role", who, features),
                route("exclude list", "List excluded members and roles"),
                route("dossiers add-interest", "Add a server dossier interest", Option("text", "Interest to add")),
                route("dossiers remove-interest", "Remove a server dossier interest", Option("text", "Interest to remove", autocomplete: true)),
                route("dossiers interests", "List built-in and server dossier interests"),
                route("embeds add", "Add or replace an embed fix", site, Option("host", "Domain of the embed fixer"),
                      Option("keep_query", "Keep the original query string", .boolean, required: false),
                      Option("upload", "Try uploading the linked video", .boolean, required: false)),
                route("embeds remove", "Remove an embed fix", site),
                route("embeds list", "List embed fixes"),
                route("embeds sticker", "Configure or clear the tracking sticker",
                      Option("sticker", "Server sticker ID or name", required: false, autocomplete: true),
                      Option("chance", "Chance to send the tracking sticker (%)", .integer, required: false, range: 1...100),
                      Option("cooldown", "Duration up to seven days, or off", required: false)),
                route("reactions add", "Add a reaction or change its chance", user, reaction,
                      Option("chance", "Chance to react (%)", .integer, required: false, range: 1...100)),
                route("reactions remove", "Remove one or all reactions for a member", user, Option("reaction", "Reaction to remove", required: false)),
                route("reactions list", "List member reactions"),
                route("tally create", "Create a tally", Option("name", "Name for the new tally"), reaction,
                      Option("words", "Comma-separated words or phrases", required: false), match,
                      Option("topic", "Comma-separated topic examples", required: false), threshold),
                route("tally topic", "Replace or clear a tally's topic", tally,
                      Option("examples", "Comma-separated topic examples", required: false), threshold),
                route("tally test", "Test keyword and tally topic scores", Option("text", "Text to score")),
                route("tally words-add", "Add words to a tally", tally, words, match),
                route("tally words-remove", "Remove words from a tally", tally, words),
                route("tally reaction", "Change the reaction for a tally", tally, reaction),
                route("tally header", "Set or clear the leaderboard header", tally, Option("text", "Leaderboard heading", required: false)),
                route("tally cooldown", "Set the per-user cooldown", tally, Option("duration", "Duration up to seven days, or off")),
                route("tally skip-urls", "Choose whether messages with a link count", tally, Option("enabled", "Skip messages containing a URL", .boolean)),
                route("tally delete", "Delete a tally and its counts", tally),
                route("tally reset", "Clear a tally's counts", tally),
                route("tally list", "List the tallies for this server"),
            ]),
        ]
    }

    package func request(
        guildID: UInt64?, root: String, path: [String] = [], options: [String: CommandValue] = [:], focused: String? = nil
    ) throws(CommandInputError) -> CommandRequest {
        guard let guildID, guildID != 0 else { throw CommandInputError("Use this command in a server.") }
        guard let definition = roots.first(where: { $0.name == root }), let route = definition.routes.first(where: { $0.path == path }) else {
            throw CommandInputError("Unknown command.")
        }
        var problems: [String] = []
        if let focused, !route.options.contains(where: { $0.autocomplete && $0.name == focused && options[focused] != nil }) {
            problems.append("This option does not offer suggestions.")
        }
        for name in options.keys.sorted() where !route.options.contains(where: { $0.name == name }) {
            problems.append("Unknown option \(name).")
        }
        for option in route.options {
            if let value = options[option.name] {
                if let problem = option.problem(with: value) { problems.append(problem) }
            } else if option.required && focused == nil {
                problems.append("Missing required option \(option.name).")
            }
        }
        if !problems.isEmpty {
            // Spec §12 gives one reply for a missing, non-integer or out-of-range score.
            if definition.kind == .general, path == ["raads", "set"] { throw CommandInputError(RaadsCommands.invalid) }
            throw CommandInputError(problems.joined(separator: "\n"))
        }
        return CommandRequest(guildID: guildID, root: definition.kind, commandName: commandName, path: path, options: options, focused: focused)
    }
}

package struct CommandRequest: Sendable {
    package let guildID: UInt64
    package let root: CommandRootKind
    package let commandName: String
    package let path: [String]
    package let options: [String: CommandValue]
    package let focused: String?

    package var isLeaderboard: Bool { root == .general && path == ["leaderboard"] }
    package var isTallyManagement: Bool { root == .admin && path.first == "tally" }

    package func string(_ name: String) -> String? { if case .string(let v) = options[name] { v } else { nil } }
    package func integer(_ name: String) -> Int? { if case .integer(let v) = options[name] { v } else { nil } }
    package func boolean(_ name: String) -> Bool? { if case .boolean(let v) = options[name] { v } else { nil } }
    package func user(_ name: String) -> UInt64? { if case .user(let v) = options[name] { v } else { nil } }
    package func channel(_ name: String) -> UInt64? { if case .channel(let id, _) = options[name] { id } else { nil } }
}

/// Only errors intended to be shown to a command user should be wrapped in this type.
package struct CommandInputError: Error, CustomStringConvertible, Equatable {
    package let description: String
    package init(_ message: String) { description = message }
}

package struct CommandAttachment: Equatable, Sendable {
    package let filename: String
    package let data: Data
}

package struct CommandMessage: Equatable, Sendable {
    package let content: String
    package let ephemeral: Bool
    package let attachment: CommandAttachment?
    package var mentionsAllowed: Bool { false }
}

package enum CommandResponse: Equatable, Sendable {
    case message(CommandMessage)
    case autocomplete([CommandChoice])

    package static func reply(_ text: String, for request: CommandRequest, filename: String = "response.txt") -> Self {
        let sharedDossier = request.root == .general && request.path == ["dossier", "view"] && request.boolean("share") == true
        return message(text, ephemeral: !request.isLeaderboard && !sharedDossier, filename: filename)
    }

    package static func failure(_ text: String = "Something went wrong. Please try again later.") -> Self {
        message(text, ephemeral: true, filename: "errors.txt")
    }

    private static func message(_ text: String, ephemeral: Bool, filename: String) -> Self {
        if text.unicodeScalars.count <= 2000 {
            return .message(CommandMessage(content: text, ephemeral: ephemeral, attachment: nil))
        }
        let file = CommandAttachment(filename: filename, data: Data(text.utf8))
        return .message(CommandMessage(content: "See the attached text file.", ephemeral: ephemeral, attachment: file))
    }

    package static func suggestions(_ choices: [CommandChoice]) -> Self {
        let valid = choices.lazy.filter { (1...100).contains($0.name.unicodeScalars.count) && (1...100).contains($0.value.unicodeScalars.count) }
        return .autocomplete(Array(valid.prefix(25)))
    }
}
