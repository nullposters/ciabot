import Foundation

package enum AdminCommands {
    package static func handle(
        _ request: CommandRequest, store: GuildStore, now: Date = Date(), stickers: [CommandSticker] = [], topicModel: TopicScoring = .off
    ) async throws -> CommandResponse {
        if request.root == .general, request.path == ["status"] {
            let settings = try await store.settings(for: request.guildID)
            let tallies = try await store.tallies(for: request.guildID)
            var text = status(settings, tallyCount: tallies.all.count, now: now)
            let enlisted = try await store.enlistedCount(for: request.guildID)
            text += "\nDossiers \(onOff(settings.dossiersEnabled)) · \(enlisted) enlisted"
            if topicModel.isConfigured || settings.randomMode == .keywords { text += "\nTopic model: \(topicModel.state)." }
            return .reply(text, for: request)
        }
        guard request.root == .admin else { throw CommandInputError("Unknown administration command.") }
        if request.path == ["dossiers", "interests"] || request.focused == "text" {
            let settings = try await store.settings(for: request.guildID)
            if request.focused == "text" {
                let filter = request.string("text") ?? ""
                return .suggestions(settings.dossierInterests.filter { filter.isEmpty || $0.localizedCaseInsensitiveContains(filter) }
                    .map { CommandChoice(name: $0, value: $0) })
            }
            return .reply("Built-in interests: " + DossierInterests.builtIn.map(\.name).joined(separator: ", ")
                + "\nServer interests: " + (settings.dossierInterests.isEmpty ? "none" : settings.dossierInterests.joined(separator: ", ")), for: request)
        }
        if request.focused == "sticker" {
            let query = (request.string("sticker") ?? "").trimmingUnicodeWhitespace().lowercased()
            let choices = stickers.filter { sticker in
                query.isEmpty || sticker.name.lowercased().contains(query) || String(sticker.id).contains(query)
            }
            return .suggestions(choices.map { CommandChoice(name: $0.name, value: String($0.id)) })
        }
        if request.path.last == "list", let group = request.path.first {
            let settings = try await store.settings(for: request.guildID)
            let lines = try list(group, settings: settings, admin: "/\(request.commandName)-admin")
            return .reply(lines, for: request, filename: "\(group).txt")
        }
        do {
            let result = try await store.updateSettings(for: request.guildID) { settings in
                var message = try edit(request, settings: &settings, now: now, stickers: stickers)
                if request.string("random_mode") == "keywords", topicModel.state != .ready {
                    message += "\nRandom words will be picked until the topic model is ready."
                }
                return message
            }
            return .reply(result, for: request)
        } catch let error as GuildSettings.ValidationError {
            throw CommandInputError(error.description)
        }
    }

    private static func status(_ settings: GuildSettings, tallyCount: Int, now: Date) -> String {
        let state: String
        if !settings.enabled { state = "off" }
        else if settings.pausedForever { state = "paused until resumed" }
        else if let end = settings.pausedUntil, now < end { state = "paused until \(timestamp(end))" }
        else { state = "watching" }
        return """
            Redaction is \(state).
            Base chance \(settings.baseChance)% · escalation \(settings.escalation)% · max chance \(settings.maxChance)%
            Random chance \(percent(settings.randomChance)) · additional word chance \(percent(settings.randomWordChance)) · mode \(settings.randomMode.rawValue)
            Trigger words \(settings.words.count) · styles \(settings.styles.count) · tallies \(tallyCount)
            Bypass prefix \(prefixText(settings.bypassPrefix))
            Embed fixes \(onOff(settings.embedsEnabled)) · rules \(settings.embedFixes.count) · tracking mode \(settings.trackingMode.rawValue)
            Tallies \(onOff(settings.talliesEnabled)) · personal reactions \(onOff(settings.reactionsEnabled))
            Channel selection covers \(settings.channelsCover.rawValue).
            """
    }

    private static func list(_ group: String, settings: GuildSettings, admin: String) throws -> String {
        let items: [String]
        let title: String
        switch group {
        case "words":
            guard !settings.words.isEmpty else { return "No trigger words yet. Add one with `\(admin) words add`." }
            title = "Trigger words"
            items = settings.words.map { "\($0.text) (\($0.mode.rawValue))" }
        case "styles":
            title = "Redaction styles"
            items = settings.styles
        case "channels":
            title = "Channel mode \(settings.channelMode.rawValue)"
            items = settings.channels.map { "<#\($0)>" }
        case "embeds":
            guard !settings.embedFixes.isEmpty else { return "No embed fixes. Add one with `\(admin) embeds add`." }
            title = "Embed fixes"
            items = settings.embedFixes.map(describe)
        case "reactions":
            guard !settings.reactions.isEmpty else { return "No member reactions. Add one with `\(admin) reactions add`." }
            title = "Member reactions"
            items = settings.reactions.map { "<@\($0.userID)> · \($0.reaction.stored) · \($0.chance)%" }
        case "exclude":
            guard !settings.exclusions.isEmpty else { return "No exclusions." }
            title = "Feature exclusions"
            items = settings.exclusions.map(describe)
        default: throw CommandInputError("Unknown list.")
        }
        return ([title] + items).joined(separator: "\n")
    }

    private static func edit(
        _ request: CommandRequest, settings: inout GuildSettings, now: Date, stickers: [CommandSticker]
    ) throws -> String {
        let admin = "/\(request.commandName)-admin"
        switch request.path {
        case ["pause"]:
            let duration: CommandDuration.Pause
            let raw = try request.requireText("duration")
            do { duration = try CommandDuration.parsePause(raw) }
            catch { throw CommandInputError(error.description) }
            switch duration {
            case .forever:
                settings.pausedForever = true
                settings.pausedUntil = nil
                return "Redaction is paused until resumed. Use `\(admin) resume` to end the pause."
            case .seconds(let seconds):
                let end = now.addingTimeInterval(Double(seconds))
                settings.pausedUntil = end
                settings.pausedForever = false
                return "Redaction is paused until \(timestamp(end))."
            }
        case ["resume"]:
            settings.pausedUntil = nil
            settings.pausedForever = false
            return "The redaction pause has ended."
        case ["set"]: return try set(request, settings: &settings)
        case ["dossiers", "add-interest"], ["dossiers", "remove-interest"]:
            let text = try request.requireText("text").trimmingUnicodeWhitespace()
            if request.path.last == "add-interest" {
                settings.dossierInterests.append(text)
                return "Added dossier interest \(text)."
            }
            let normalized = text.unicodeScalars.map(\.simpleLowercase)
            guard let index = settings.dossierInterests.firstIndex(where: { $0.unicodeScalars.map(\.simpleLowercase) == normalized }) else {
                throw CommandInputError("Choose one of this server's custom dossier interests.")
            }
            let removed = settings.dossierInterests.remove(at: index)
            settings.dossierExamples.removeAll { $0.interest.utf8.elementsEqual(removed.utf8) }
            settings.dossierReactions.removeAll { $0.interest.utf8.elementsEqual(removed.utf8) }
            return "Removed dossier interest \(removed)."
        case ["words", "add-bulk"]:
            let mode = try MatchMode.parse(request.string("match"))
            let result = try BulkWords.edit(settings.words, input: request.requireText("words"), mode: mode)
            settings.words = result.words
            var reply = "Added \(result.added) (\(mode.rawValue) mode), \(result.words.count) total."
            if let last = result.last { reply += " Last added: \(last)." }
            return reply + "\nAlready listed: \(result.alreadyListed). Repeated: \(result.repeated). Too long: \(result.tooLong)."
                + " Cut off at the \(GuildSettings.maxWords)-word limit: \(result.cut)."
        case ["words", "add"], ["words", "remove"]:
            let text = MatchTerm.cleanedText(try request.requireText("text"))
            let mode = request.string("match").flatMap(MatchMode.init(rawValue:)) ?? .word
            let word = MatchTerm(text: text, mode: mode)
            let position = settings.words.firstIndex { $0.normalizedScalars == word.normalizedScalars }
            if request.path.last == "add" {
                if position != nil {
                    throw CommandInputError("That trigger word is a duplicate. See `\(admin) words list`.")
                }
                settings.words.append(word)
                return "Added trigger word \(text) (\(mode.rawValue))."
            }
            guard let position else {
                throw CommandInputError("That word is absent. See `\(admin) words list`.")
            }
            return "Removed trigger word \(settings.words.remove(at: position).text)."
        case ["styles", "add"], ["styles", "remove"]:
            let text = try request.requireText("text").trimmingUnicodeWhitespace()
            if request.path.last == "add" {
                settings.styles.append(text)
                return "Added style \(text)."
            }
            guard let position = settings.styles.firstIndex(where: { $0.utf8.elementsEqual(text.utf8) }) else {
                throw CommandInputError("That style is absent. See `\(admin) styles list`.")
            }
            settings.styles.remove(at: position)
            return "Removed style \(text)."
        case ["channels", "allow"], ["channels", "deny"], ["channels", "clear"]:
            return try channels(request, settings: &settings)
        case ["channels", "scope"]:
            guard let scope = request.string("covers").flatMap(ChannelsCover.init(rawValue:)) else {
                throw CommandInputError("Choose redaction or everything.")
            }
            settings.channelsCover = scope
            return scope == .redaction ? "Channel selection applies to redaction only."
                : "Channel selection applies to redaction, tallies, embed fixes, personal reactions and dossiers."
        case ["exclude", "add"], ["exclude", "remove"]:
            return try exclusion(request, settings: &settings)
        case ["embeds", "add"], ["embeds", "remove"]: return try embeds(request, settings: &settings)
        case ["embeds", "sticker"]:
            if request.options.isEmpty { settings.trackingSticker = nil }
            if let raw = request.string("sticker") {
                let query = raw.trimmingUnicodeWhitespace()
                let sticker: CommandSticker
                if let found = stickers.first(where: { String($0.id) == query }) { sticker = found }
                else {
                    let matches = stickers.filter { $0.name.caseInsensitiveCompare(query) == .orderedSame }
                    guard let found = matches.first else { throw CommandInputError("Choose a sticker belonging to this server.") }
                    guard matches.count == 1 else { throw CommandInputError("Several stickers have that name. Choose one by ID.") }
                    sticker = found
                }
                settings.trackingSticker = sticker.id
            }
            if let chance = request.integer("chance") { settings.trackingStickerChance = chance }
            if let raw = request.string("cooldown") {
                do { settings.trackingStickerCooldown = try CommandDuration.parseCooldown(raw) }
                catch { throw CommandInputError(error.description) }
            }
            return "Tracking sticker: \(settings.trackingSticker.map(String.init) ?? "off"). Chance: \(settings.trackingStickerChance)%. Cooldown: \(settings.trackingStickerCooldown)s."
        case ["reactions", "add"], ["reactions", "remove"]: return try reactions(request, settings: &settings)
        default: throw CommandInputError("Unknown administration command.")
        }
    }

    private static func set(_ request: CommandRequest, settings: inout GuildSettings) throws -> String {
        var changes: [String] = []
        func change<Value>(_ field: WritableKeyPath<GuildSettings, Value>, _ label: String, _ value: Value?, format: (Value) -> String) {
            guard let value else { return }
            changes.append("\(label) \(format(settings[keyPath: field])) → \(format(value))")
            settings[keyPath: field] = value
        }
        change(\.baseChance, "Base chance", request.integer("base_chance")) { "\($0)%" }
        change(\.escalation, "Escalation", request.integer("escalation")) { "\($0)%" }
        change(\.maxChance, "Max chance", request.integer("max_chance")) { "\($0)%" }
        change(\.randomChance, "Random chance", request.options["random_chance"]?.percentageHundredths, format: percent)
        change(\.randomWordChance, "Random word chance", request.options["random_word_chance"]?.percentageHundredths, format: percent)
        change(\.randomMode, "Random mode", request.string("random_mode").flatMap(RandomMode.init(rawValue:))) { $0.rawValue }
        let prefix = request.string("bypass_prefix").map { $0.lowercased() == "off" ? "" : $0 }
        change(\.bypassPrefix, "Bypass prefix", prefix, format: prefixText)
        change(\.enabled, "Redaction", request.boolean("enabled"), format: onOff)
        change(\.reactionsEnabled, "Personal reactions", request.boolean("reactions"), format: onOff)
        change(\.talliesEnabled, "Tallies", request.boolean("tallies"), format: onOff)
        change(\.dossiersEnabled, "Dossiers", request.boolean("dossiers"), format: onOff)
        change(\.embedsEnabled, "Embed fixes", request.boolean("embeds"), format: onOff)
        change(\.embedsMode, "Embed mode", request.string("embeds_mode").flatMap(EmbedsMode.init(rawValue:))) { $0.rawValue }
        change(\.trackingMode, "Tracking mode", request.string("tracking_mode").flatMap(TrackingMode.init(rawValue:))) { $0.rawValue }
        guard !changes.isEmpty else { throw CommandInputError("Choose at least one option for `/\(request.commandName)-admin set`.") }
        return changes.joined(separator: "\n")
    }

    private static func channels(_ request: CommandRequest, settings: inout GuildSettings) throws -> String {
        if request.path.last == "clear" {
            if let id = request.channel("channel") {
                guard let index = settings.channels.firstIndex(of: id) else { throw CommandInputError("<#\(id)> is absent from the channel list.") }
                settings.channels.remove(at: index)
            } else { settings.channels.removeAll() }
            if settings.channels.isEmpty { settings.channelMode = .all }
            return "Channel mode \(settings.channelMode.rawValue). Listed channels \(settings.channels.count)."
        }
        guard let id = request.channel("channel") else { throw CommandInputError("Choose a channel.") }
        let mode: ChannelMode = request.path.last == "allow" ? .allow : .deny
        if !settings.channels.isEmpty && settings.channelMode != mode {
            throw CommandInputError("Clear the current list with `/\(request.commandName)-admin channels clear` before switching modes.")
        }
        guard !settings.channels.contains(id) else { throw CommandInputError("<#\(id)> is already listed.") }
        settings.channels.append(id)
        settings.channelMode = mode
        return "Added <#\(id)> to the \(mode.rawValue) list."
    }

    private static func exclusion(_ request: CommandRequest, settings: inout GuildSettings) throws -> String {
        guard case let .mentionable(target) = request.options["who"], target != .role(request.guildID) else {
            throw CommandInputError("Choose a member or a role other than @everyone.")
        }
        let selected = request.string("features").flatMap(ExclusionFeature.init(rawValue:)).map { Set([$0]) }
            ?? Set(ExclusionFeature.allCases)
        let index = settings.exclusions.firstIndex { $0.target == target }
        let previous = index.map { settings.exclusions[$0].features } ?? []
        let adding = request.path.last == "add"
        let updated = adding ? previous.union(selected) : previous.subtracting(selected)
        guard updated != previous else {
            throw CommandInputError(adding ? "Already excluded from the selected features." : "No matching feature exclusion.")
        }
        let entry = Exclusion(target: target, features: updated)
        if let index {
            if updated.isEmpty { settings.exclusions.remove(at: index) }
            else { settings.exclusions[index] = entry }
        } else { settings.exclusions.append(entry) }
        return describe(entry)
    }

    private static func describe(_ entry: Exclusion) -> String {
        let mention = switch entry.target { case .user(let id): "<@\(id)>"; case .role(let id): "<@&\(id)>" }
        let names = ExclusionFeature.allCases.filter(entry.features.contains).map(\.rawValue)
        let features = names.count == ExclusionFeature.allCases.count ? "everything" : names.joined(separator: ", ")
        return "\(mention) excluded from \(features.isEmpty ? "nothing" : features)."
    }

    private static func embeds(_ request: CommandRequest, settings: inout GuildSettings) throws -> String {
        let rawSite = try request.requireText("site")
        let site = try? EmbedRule.normalizedSite(rawSite)
        if request.path.last == "remove" {
            guard let site else { throw CommandInputError("Enter a valid site domain.") }
            guard let index = settings.embedFixes.firstIndex(where: { $0.site == site }) else {
                throw CommandInputError("No embed fix exists for \(site).")
            }
            settings.embedFixes.remove(at: index)
            return "Removed the embed fix for \(site)."
        }
        let rawHost = try request.requireText("host")
        let host = try? EmbedRule.normalizedHost(rawHost)
        guard let site, let host else {
            var problems: [String] = []
            if site == nil { problems.append("Enter a valid site domain.") }
            if host == nil { problems.append("Enter a valid fixer host domain.") }
            throw CommandInputError(problems.joined(separator: "\n"))
        }
        let rule: EmbedRule
        let index = settings.embedFixes.firstIndex { $0.site == site }
        let upload = request.boolean("upload") ?? index.map { settings.embedFixes[$0].upload } ?? false
        do { rule = try EmbedRule(storedSite: site, storedHost: host, keepQuery: request.boolean("keep_query") ?? false, upload: upload) }
        catch { throw CommandInputError("The fixer host must be outside the site's domain.") }
        if let index {
            let old = settings.embedFixes[index]
            settings.embedFixes[index] = rule
            return "Updated embed fix from \(describe(old)) to \(describe(rule))."
        }
        settings.embedFixes.append(rule)
        return "Added embed fix \(describe(rule))."
    }

    private static func reactions(_ request: CommandRequest, settings: inout GuildSettings) throws -> String {
        guard let user = request.user("user") else { throw CommandInputError("Choose a member.") }
        do {
            if request.path.last == "add" {
                let rule = try UserReactionRule(userID: user, reaction: request.requireText("reaction"), chance: request.integer("chance") ?? 100)
                if let index = settings.reactions.firstIndex(where: { $0.userID == user && $0.reaction.stored.utf8.elementsEqual(rule.reaction.stored.utf8) }) {
                    let old = settings.reactions[index].chance
                    settings.reactions[index] = rule
                    return "<@\(user)> · \(rule.reaction.stored) · \(old)% → \(rule.chance)%"
                }
                settings.reactions.append(rule)
                return "Added \(rule.reaction.stored) for <@\(user)> at \(rule.chance)%."
            }
            let reaction = try request.string("reaction").map { try ReactionValue($0).stored }
            let before = settings.reactions.count
            settings.reactions.removeAll { rule in
                rule.userID == user && (reaction.map { rule.reaction.stored.utf8.elementsEqual($0.utf8) } ?? true)
            }
            guard settings.reactions.count < before else { throw CommandInputError("No matching reaction for <@\(user)>.") }
            let removed = before - settings.reactions.count
            return "Removed \(removed) reaction \(removed == 1 ? "rule" : "rules") for <@\(user)>."
        } catch let error as ReactionValue.ValidationError { throw CommandInputError(error.description) }
    }

    private static func describe(_ rule: EmbedRule) -> String {
        "\(rule.site) → \(rule.host) (keep query \(onOff(rule.keepQuery)), upload \(onOff(rule.upload)))"
    }
    private static func onOff(_ value: Bool) -> String { value ? "on" : "off" }
    private static func percent(_ hundredths: Int) -> String {
        "\(Decimal(hundredths) / 100)%"
    }
    private static func prefixText(_ value: String) -> String { value.isEmpty ? "off" : value }
    private static func timestamp(_ date: Date) -> String {
        guard let seconds = Int64(exactly: date.timeIntervalSince1970.rounded(.down)) else { return "the stored end time" }
        return "<t:\(seconds):f>"
    }
}

private extension CommandRequest {
    func requireText(_ name: String) throws(CommandInputError) -> String {
        guard let text = string(name) else { throw CommandInputError("Enter a value for \(name).") }
        return text
    }
}
