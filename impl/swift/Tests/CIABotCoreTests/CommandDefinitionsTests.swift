import Foundation
import Testing

@testable import CIABotCore

@Test("Registration and routing share every command, group, required option and optional option", arguments: ["cia", "field-office"])
private func completeCommandTree(name: String) throws {
    let definitions = CommandDefinitions(commandName: name)
    #expect(definitions.roots.map(\.name) == [name, "\(name)-admin"])
    let guildOnly = definitions.roots.allSatisfy(\.guildOnly)
    #expect(guildOnly)
    #expect(definitions.roots.filter(\.requiresManageMessages).map(\.name) == ["\(name)-admin"])
    let expected: [[String]] = [
        ["status", "leaderboard tally", "dossier enlist", "dossier forget", "dossier view agent? share?",
         "raads set score", "raads view", "raads forget", "raads take", "raads leaderboard join?"],
        ["pause duration", "resume", "export data? dossiers?", "import file", "words add text match?", "words add-bulk words match?", "words remove text", "words list",
         "styles add text", "styles remove text", "styles list",
         "set base_chance? escalation? max_chance? random_chance? random_word_chance? random_mode? bypass_prefix? enabled? tallies? dossiers? reactions? embeds? embeds_mode? tracking_mode?",
         "channels allow channel", "channels deny channel", "channels clear channel?", "channels list", "channels scope covers",
         "exclude add who features?", "exclude remove who features?", "exclude list",
         "dossiers add-interest text", "dossiers remove-interest text", "dossiers interests",
         "embeds add site host keep_query? upload?", "embeds remove site", "embeds list", "embeds sticker sticker? chance? cooldown?",
         "reactions add user reaction chance?", "reactions remove user reaction?", "reactions list",
         "tally create name reaction words? match? topic? threshold?", "tally topic tally examples? threshold?", "tally test text", "tally words-add tally words match?", "tally words-remove tally words",
         "tally reaction tally reaction", "tally header tally text?", "tally cooldown tally duration", "tally skip-urls tally enabled",
         "tally delete tally", "tally reset tally", "tally list"],
    ]
    for (root, signatures) in zip(definitions.roots, expected) {
        let actual = root.routes.map { route in
            (route.path + route.options.map { $0.name + ($0.required ? "" : "?") }).joined(separator: " ")
        }
        #expect(actual.sorted() == signatures.sorted())
        #expect(Set(root.groupDescriptions.keys) == Set(root.routes.filter { $0.path.count == 2 }.map { $0.path[0] }))
        for route in root.routes {
            var options: [String: CommandValue] = [:]
            for option in route.options where option.required {
                switch option.kind {
                case .boolean: options[option.name] = .boolean(true)
                case .integer: options[option.name] = .integer(option.minValue ?? 1)
                case .number: options[option.name] = .number(0.01)
                case .string: options[option.name] = .string(option.choices.first?.value ?? "value")
                case .user: options[option.name] = .user(1)
                case .mentionable: options[option.name] = .mentionable(.user(2))
                case .attachment: options[option.name] = .attachment(3)
                case .channel: options[option.name] = .channel(id: 2, type: 0)
                }
            }
            let request = try definitions.request(guildID: 1, root: root.name, path: route.path, options: options)
            #expect(request.root == root.kind)
            #expect(request.commandName == name)
            #expect(request.path == route.path)
            #expect(request.options == options)
            if case .message(let message) = CommandResponse.reply("@everyone", for: request) {
                #expect(message.ephemeral == (!request.isLeaderboard))
                #expect(!message.mentionsAllowed)
            } else {
                Issue.record("Expected a message reply for \(root.name) \(route.path)")
            }
        }
    }
}

@Test("Option metadata carries the Discord picker, limits, choices, and autocomplete constraints")
private func commandOptionMetadata() {
    let roots = CommandDefinitions().roots
    for root in roots {
        #expect((1...100).contains(root.description.unicodeScalars.count))
        for route in root.routes {
            #expect((1...100).contains(route.description.unicodeScalars.count))
            #expect(route.options.prefix(while: \.required).count == route.options.filter(\.required).count)
            for option in route.options {
                #expect((1...100).contains(option.description.unicodeScalars.count))
                #expect(option.autocomplete == (["tally", "sticker"].contains(option.name) || (route.path == ["dossiers", "remove-interest"] && option.name == "text")))
                switch option.name {
                case "threshold": #expect(option.kind == .integer && option.minValue == 1 && option.maxValue == 100)
                case "score": #expect(option.kind == .integer && option.minValue == 0 && option.maxValue == 240)
                case "random_chance", "random_word_chance":
                    #expect(option.kind == .number && option.minValue == 0 && option.maxValue == 100)
                case "base_chance", "max_chance", "escalation", "chance":
                    #expect(option.kind == .integer)
                    #expect(option.minValue == (option.name == "chance" ? 1 : 0))
                    #expect(option.maxValue == 100)
                case "enabled", "embeds", "keep_query", "upload", "tallies", "reactions", "data", "dossiers", "share", "join":
                    #expect(option.kind == .boolean)
                case "file": #expect(option.kind == .attachment)
                case "channel":
                    #expect(option.kind == .channel)
                    #expect(Set(option.channelTypes) == [0, 2, 5, 13, 15, 16])
                case "user", "agent": #expect(option.kind == .user)
                case "who": #expect(option.kind == .mentionable)
                default: #expect(option.kind == .string)
                }
                switch option.name {
                case "random_mode": #expect(option.choices.map(\.value) == ["words", "keywords"])
                case "match": #expect(option.choices.map(\.value) == ["word", "substring"])
                case "features": #expect(option.choices.map(\.value) == ["redaction", "tallies", "embeds", "reactions", "dossiers", "everything"])
                case "covers": #expect(option.choices.map(\.value) == ["redaction", "everything"])
                case "embeds_mode": #expect(option.choices.map(\.value) == ["reply", "replace"])
                case "tracking_mode": #expect(option.choices.map(\.value) == ["clean", "fake"])
                default: #expect(option.choices.isEmpty)
                }
                if option.name == "bypass_prefix" { #expect(option.maxLength == 10) }
            }
        }
    }
}

@Test("Invalid routes and malformed options are rejected before dispatch")
private func rejectInvalidRequests() throws {
    let definitions = CommandDefinitions(commandName: "agency")
    for guild in [nil, UInt64(0)] {
        #expect(throws: CommandInputError.self) { try definitions.request(guildID: guild, root: "agency", path: ["status"]) }
    }
    for (root, path) in [("cia", ["status"]), ("cia-admin", ["resume"]), ("agency", ["resume"]),
                         ("agency-admin", ["words"]), ("leaderboard", []), ("tally", ["list"])] {
        #expect(throws: CommandInputError.self) { try definitions.request(guildID: 1, root: root, path: path) }
    }
    let error = try #require(throws: CommandInputError.self) {
        try definitions.request(guildID: 1, root: "agency-admin", path: ["set"], options: [
            "base_chance": .integer(-1), "max_chance": .integer(101), "enabled": .string("yes"),
            "embeds_mode": .string("both"), "tracking_mode": .string("unknown"), "extra": .boolean(false),
            "bypass_prefix": .string(String(repeating: "e\u{301}", count: 6)),
        ])
    }
    for field in ["base_chance", "max_chance", "enabled", "embeds_mode", "tracking_mode", "extra", "bypass_prefix"] {
        #expect(error.description.contains(field))
    }
    let missing = try #require(throws: CommandInputError.self) {
        try definitions.request(guildID: 1, root: "agency-admin", path: ["tally", "create"])
    }
    for field in ["name", "reaction"] { #expect(missing.description.contains(field)) }
    for channel in [CommandValue.channel(id: 7, type: 12), .channel(id: 0, type: 0), .user(7)] {
        #expect(throws: CommandInputError.self) {
            try definitions.request(guildID: 1, root: "agency-admin", path: ["channels", "allow"], options: ["channel": channel])
        }
    }
    let valid = try definitions.request(guildID: 1, root: "agency-admin", path: ["channels", "allow"],
                                        options: ["channel": .channel(id: .max, type: 16)])
    #expect(valid.channel("channel") == UInt64.max)
}

@Test("Autocomplete accepts a partial request only for a focused suggestion option")
private func autocompleteRequests() throws {
    let definitions = CommandDefinitions()
    let partial = try definitions.request(guildID: .max, root: "cia-admin", path: ["tally", "words-add"], options: ["tally": .string("")], focused: "tally")
    #expect(partial.guildID == UInt64.max)
    #expect(partial.focused == "tally")
    #expect(partial.string("tally") == "")
    #expect(partial.string("words") == nil)
    for focus in ["tally", "words", "unknown"] {
        #expect(throws: CommandInputError.self) {
            try definitions.request(guildID: 1, root: "cia-admin", path: ["tally", "words-add"], options: ["words": .string("x")], focused: focus)
        }
    }
    let sticker = try definitions.request(guildID: 1, root: "cia-admin", path: ["embeds", "sticker"], options: ["sticker": .string("s")], focused: "sticker")
    #expect(sticker.string("sticker") == "s")
}

@Test("Reply boundaries preserve Unicode content in attachments and failures stay private")
private func commandReplyPolicy() throws {
    let request = try CommandDefinitions().request(guildID: 1, root: "cia", path: ["leaderboard"], options: ["tally": .string("js")])
    let atLimit = String(repeating: "e\u{301}", count: 1000)
    guard case .message(let inline) = CommandResponse.reply(atLimit, for: request) else {
        Issue.record("Missing inline reply")
        return
    }
    #expect(inline.content == atLimit)
    #expect(inline.attachment == nil)
    #expect(!inline.ephemeral)
    let overflow = atLimit + "x"
    guard case .message(let file) = CommandResponse.reply(overflow, for: request, filename: "standings.txt"),
          case .message(let failure) = CommandResponse.failure() else {
        Issue.record("Missing reply")
        return
    }
    #expect(file.attachment?.data == Data(overflow.utf8))
    #expect(file.attachment?.filename == "standings.txt")
    #expect(!file.ephemeral)
    #expect(!file.mentionsAllowed)
    #expect(failure.ephemeral)
    #expect(!failure.mentionsAllowed)
    #expect(!failure.content.isEmpty)
}

@Test("Autocomplete replies preserve choice order and fit Discord's count and string limits")
private func boundedAutocompleteChoices() {
    let choices = (1...26).map { CommandChoice(name: "Choice \($0)", value: String($0)) }
    let invalid = [CommandChoice(name: "", value: "value"), CommandChoice(name: "too long", value: String(repeating: "x", count: 101))]
    #expect(CommandResponse.suggestions(invalid + choices) == .autocomplete(Array(choices.prefix(25))))
}
