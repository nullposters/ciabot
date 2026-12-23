import Foundation

package enum ChannelMode: String, Codable, Sendable {
    case all, allow, deny
}

package enum EmbedsMode: String, Codable, Sendable {
    case reply, replace
}

package enum TrackingMode: String, Codable, Sendable {
    case clean, fake
}

package enum RandomMode: String, Codable, Sendable {
    case words, keywords
}

/// The JSON payload of a guild row. Tally definitions and counts live in separate rows.
package struct GuildSettings: Codable, Sendable {
    package struct ValidationError: Error, CustomStringConvertible {
        package let problems: [String]
        package var description: String { problems.joined(separator: "\n") }
    }

    package static let defaults = Self()
    package static let maxWords = 1_000
    package var enabled = true
    package var baseChance = Redaction.Chances().base
    package var escalation = Redaction.Chances().escalation
    package var maxChance = Redaction.Chances().max
    package var randomChance = 50
    package var randomWordChance = 800
    package var randomMode = RandomMode.words
    package var bypassPrefix = ">>"
    package var words: [MatchTerm] = []
    package var styles = Redaction.defaultStyles
    package var channelMode = ChannelMode.all
    package var channelsCover = ChannelsCover.redaction
    package var reactionsEnabled = true
    package var talliesEnabled = true
    package var exclusions: [Exclusion] = []
    package var dossiersEnabled = false
    package var dossierInterests: [String] = []
    package var dossierExamples: [DossierExamples] = []
    package var dossierReactions: [DossierReaction] = []
    package var dossierChannels: [UInt64] = []
    package var channels: [UInt64] = []
    package var pausedUntil: Date?
    package var pausedForever = false
    package var embedsEnabled = true
    package var embedsMode = EmbedsMode.replace
    package var trackingMode = TrackingMode.clean
    package var trackingSticker: UInt64?
    package var trackingStickerChance = 100
    package var trackingStickerCooldown = 0
    package var embedFixes = EmbedRules.defaults.all
    package var reactions = UserReactionRules.defaults.all

    package init() {}

    package func isPaused(at now: Date) -> Bool {
        pausedForever || pausedUntil.map { now < $0 } == true
    }

    private func validationProblems(guildID: UInt64?) -> [String] {
        var problems: [String] = []
        for (name, percent) in [("Base chance", baseChance), ("Escalation", escalation), ("Max chance", maxChance)] {
            if !(0...100).contains(percent) {
                problems.append("\(name) must be between 0 and 100.")
            }
        }
        if maxChance < baseChance { problems.append("Max chance must be at least the base chance.") }
        for (name, value) in [("Random chance", randomChance), ("Random word chance", randomWordChance)] {
            if !(0...10_000).contains(value) { problems.append("\(name) must be between 0 and 10000 hundredths of a percent.") }
        }
        if bypassPrefix.unicodeScalars.count > 10 { problems.append("Bypass prefix exceeds 10 characters.") }
        if bypassPrefix.hasEdgeWhitespace { problems.append("Bypass prefix starts or ends with whitespace.") }

        if words.count > Self.maxWords { problems.append("At most \(Self.maxWords) trigger words are allowed.") }
        var seenWords: Set<[Unicode.Scalar]> = []
        for (index, word) in words.enumerated() {
            let label = "Trigger word \(index + 1)"
            let scalars = word.text.unicodeScalars
            if word.text.trimmingUnicodeWhitespace().isEmpty { problems.append("\(label) is blank.") }
            if word.text.hasEdgeWhitespace { problems.append("\(label) starts or ends with whitespace.") }
            if scalars.count > 100 { problems.append("\(label) exceeds 100 characters.") }
            if !seenWords.insert(scalars.map(\.simpleLowercase)).inserted { problems.append("\(label) is a duplicate.") }
        }

        if !(1...50).contains(styles.count) { problems.append("Choose between 1 and 50 redaction styles.") }
        var seenStyles: Set<[UInt8]> = []
        for (index, style) in styles.enumerated() {
            let label = "Redaction style \(index + 1)"
            if style.trimmingUnicodeWhitespace().isEmpty { problems.append("\(label) is blank.") }
            if style.unicodeScalars.count > 100 { problems.append("\(label) exceeds 100 characters.") }
            if style.unicodeScalars.contains("`") { problems.append("\(label) contains a backtick.") }
            if !seenStyles.insert(Array(style.utf8)).inserted { problems.append("\(label) is a duplicate.") }
        }

        if channels.count > 500 { problems.append("At most 500 channels are allowed.") }
        var seenChannels: Set<UInt64> = []
        for id in channels {
            if id == 0 { problems.append("Channel ID must be nonzero.") }
            if !seenChannels.insert(id).inserted { problems.append("Channel \(id) is a duplicate.") }
        }
        if trackingSticker == 0 { problems.append("Tracking sticker ID must be nonzero.") }
        if !(1...100).contains(trackingStickerChance) { problems.append("Sticker chance must be between 1 and 100.") }
        if !(0...604_800).contains(trackingStickerCooldown) { problems.append("Sticker cooldown must be between 0 and 604800 seconds.") }

        // Individual rules are validated by their initializers. Report every collection violation here.
        if embedFixes.count > 20 { problems.append("At most 20 embed rules are allowed.") }
        var sites: Set<String> = []
        for rule in embedFixes where !sites.insert(rule.site).inserted {
            problems.append("Duplicate embed rule for \(rule.site).")
        }
        if reactions.count > 25 { problems.append("At most 25 reaction rules are allowed.") }
        var spellingsByUser: [UInt64: Set<[UInt8]>] = [:]
        for (index, rule) in reactions.enumerated() {
            if !spellingsByUser[rule.userID, default: []].insert(Array(rule.reaction.stored.utf8)).inserted {
                problems.append("Reaction rule \(index + 1) repeats a reaction for user \(rule.userID).")
            }
        }
        problems += exclusionProblems(guildID: guildID)
        if !DossierInterests.isValid(dossierInterests) {
            problems.append("Choose up to 20 distinct custom interests of 1–40 characters, without surrounding whitespace or built-in names.")
        }
        if dossierChannels.count > 50 || dossierChannels.contains(0) || Set(dossierChannels).count != dossierChannels.count {
            problems.append("dossier_channels allows up to 50 distinct nonzero channel IDs.")
        }
        return problems
    }

    /// Check the final values together after applying an edit to a copy of the saved settings.
    package func validate(guildID: UInt64? = nil) throws(ValidationError) {
        var problems = validationProblems(guildID: guildID)
        var normalized = self
        var skipped: [String] = []
        normalized.resolveDossierEntries(problems: &problems, skipped: &skipped)
        problems += skipped
        if normalized.dossierExamples != dossierExamples || normalized.dossierReactions != dossierReactions {
            problems.append("Dossier entries must use their interest's own spelling and order.")
        }
        if !problems.isEmpty { throw ValidationError(problems: problems) }
    }

    func dossierReaction(for interest: String) -> DossierReaction? {
        dossierReactions.first { $0.interest.utf8.elementsEqual(interest.utf8) }
    }

    /// Collect dossier diagnostics in input order as the entries are resolved for import.
    mutating func normalizeAndValidateImport(guildID: UInt64, sourceRows: [String: [Int]],
                                            problems: inout [String], skipped: inout [String]) {
        resolveDossierEntries(sourceRows: sourceRows, problems: &problems, skipped: &skipped)
        problems += validationProblems(guildID: guildID)
    }

    private mutating func resolveDossierEntries(sourceRows: [String: [Int]] = [:],
                                               problems: inout [String], skipped: inout [String]) {
        guard !dossierExamples.isEmpty || !dossierReactions.isEmpty else { return }
        dossierExamples = DossierInterests.resolve(dossierExamples, key: "dossier_examples", names: dossierInterests,
                                                  rejectsBuiltIns: true, sourceRows: sourceRows["dossier_examples"],
                                                  problems: &problems, skipped: &skipped)
        let names = DossierInterests.builtIn.map(\.name) + dossierInterests
        dossierReactions = DossierInterests.resolve(dossierReactions, key: "dossier_reactions", names: names,
                                                   rejectsBuiltIns: false, sourceRows: sourceRows["dossier_reactions"],
                                                   problems: &problems, skipped: &skipped)
    }

    private enum CodingKeys: String, CodingKey {
        case enabled, escalation, words, styles, channels, reactions
        case baseChance = "base_chance", maxChance = "max_chance", bypassPrefix = "bypass_prefix"
        case randomChance = "random_chance", randomWordChance = "random_word_chance", randomMode = "random_mode"
        case channelMode = "channel_mode", pausedUntil = "paused_until", pausedForever = "paused_forever"
        case channelsCover = "channels_cover", reactionsEnabled = "reactions_enabled", talliesEnabled = "tallies_enabled"
        case exclusions
        case dossiersEnabled = "dossiers_enabled", dossierInterests = "dossier_interests"
        case dossierExamples = "dossier_examples", dossierReactions = "dossier_reactions", dossierChannels = "dossier_channels"
        case embedsEnabled = "embeds_enabled", embedsMode = "embeds_mode", trackingSticker = "tracking_sticker"
        case trackingMode = "tracking_mode"
        case trackingStickerChance = "tracking_sticker_chance", trackingStickerCooldown = "tracking_sticker_cooldown"
        case embedFixes = "embed_fixes"
    }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        enabled = try fields.decode(Bool.self, forKey: .enabled)
        baseChance = try fields.decode(Int.self, forKey: .baseChance)
        escalation = try fields.decode(Int.self, forKey: .escalation)
        maxChance = try fields.decode(Int.self, forKey: .maxChance)
        if fields.contains(.randomChance) { randomChance = try fields.decode(Int.self, forKey: .randomChance) }
        if fields.contains(.randomWordChance) { randomWordChance = try fields.decode(Int.self, forKey: .randomWordChance) }
        if fields.contains(.randomMode) { randomMode = try fields.decode(RandomMode.self, forKey: .randomMode) }
        bypassPrefix = try fields.decode(String.self, forKey: .bypassPrefix)
        words = try fields.decode([MatchTerm].self, forKey: .words)
        styles = try fields.decode([String].self, forKey: .styles)
        channelMode = try fields.decode(ChannelMode.self, forKey: .channelMode)
        if fields.contains(.channelsCover) { channelsCover = try fields.decode(ChannelsCover.self, forKey: .channelsCover) }
        if fields.contains(.reactionsEnabled) { reactionsEnabled = try fields.decode(Bool.self, forKey: .reactionsEnabled) }
        if fields.contains(.talliesEnabled) { talliesEnabled = try fields.decode(Bool.self, forKey: .talliesEnabled) }
        if fields.contains(.exclusions) { exclusions = try fields.decode([Exclusion].self, forKey: .exclusions) }
        if fields.contains(.dossiersEnabled) { dossiersEnabled = try fields.decode(Bool.self, forKey: .dossiersEnabled) }
        if fields.contains(.dossierInterests) { dossierInterests = try fields.decode([String].self, forKey: .dossierInterests) }
        if fields.contains(.dossierExamples) { dossierExamples = try fields.decode([DossierExamples].self, forKey: .dossierExamples) }
        if fields.contains(.dossierReactions) { dossierReactions = try fields.decode([DossierReaction].self, forKey: .dossierReactions) }
        if fields.contains(.dossierChannels) { dossierChannels = try fields.decode([UInt64].self, forKey: .dossierChannels) }
        channels = try fields.decode([UInt64].self, forKey: .channels)
        pausedUntil = try fields.decodeIfPresent(Date.self, forKey: .pausedUntil)
        pausedForever = try fields.decode(Bool.self, forKey: .pausedForever)
        embedsEnabled = try fields.decode(Bool.self, forKey: .embedsEnabled)
        // Existing rows predate replace mode. Only a newly observed guild starts in replace mode.
        embedsMode = fields.contains(.embedsMode) ? try fields.decode(EmbedsMode.self, forKey: .embedsMode) : .reply
        if fields.contains(.trackingMode) { trackingMode = try fields.decode(TrackingMode.self, forKey: .trackingMode) }
        trackingSticker = try fields.decodeIfPresent(UInt64.self, forKey: .trackingSticker)
        if fields.contains(.trackingStickerChance) { trackingStickerChance = try fields.decode(Int.self, forKey: .trackingStickerChance) }
        if fields.contains(.trackingStickerCooldown) { trackingStickerCooldown = try fields.decode(Int.self, forKey: .trackingStickerCooldown) }
        if fields.contains(.embedFixes) {
            embedFixes = try fields.decode([EmbedRule].self, forKey: .embedFixes)
            // Adopt the new defaults only for older rows with the exact original rule list.
            if !fields.contains(.trackingMode), embedFixes == EmbedRules.previousDefaults.all {
                embedFixes = EmbedRules.defaults.all
            }
        }
        if fields.contains(.reactions) { reactions = try fields.decode([UserReactionRule].self, forKey: .reactions) }
        try validate()
    }
}

private extension String {
    var hasEdgeWhitespace: Bool {
        unicodeScalars.first?.properties.isWhitespace == true || unicodeScalars.last?.properties.isWhitespace == true
    }
}

extension MatchMode: Codable {}

extension MatchTerm: Codable {
    private enum CodingKeys: CodingKey { case text, mode }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        let mode = fields.contains(.mode) ? try fields.decode(MatchMode.self, forKey: .mode) : .word
        try self.init(text: fields.decode(String.self, forKey: .text), mode: mode)
    }

    package func encode(to encoder: Encoder) throws {
        var fields = encoder.container(keyedBy: CodingKeys.self)
        try fields.encode(text, forKey: .text)
        try fields.encode(mode, forKey: .mode)
    }
}

extension EmbedRule: Codable {
    private enum CodingKeys: String, CodingKey { case site, host, keepQuery = "keep_query", upload }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        let site = try fields.decode(String.self, forKey: .site)
        // Rules predating the upload flag enabled it only for Instagram.
        let upload = fields.contains(.upload) ? try fields.decode(Bool.self, forKey: .upload)
            : EmbedRules.previousDefaults.all.first(where: { $0.site == site })?.upload ?? false
        try self.init(
            storedSite: site,
            storedHost: fields.decode(String.self, forKey: .host),
            keepQuery: fields.decodeIfPresent(Bool.self, forKey: .keepQuery) ?? false, upload: upload
        )
    }

    package func encode(to encoder: Encoder) throws {
        var fields = encoder.container(keyedBy: CodingKeys.self)
        try fields.encode(site, forKey: .site)
        try fields.encode(host, forKey: .host)
        try fields.encode(keepQuery, forKey: .keepQuery)
        try fields.encode(upload, forKey: .upload)
    }
}

extension UserReactionRule: Codable {
    private enum CodingKeys: CodingKey { case user, reaction, chance }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        try self.init(
            userID: fields.decode(UInt64.self, forKey: .user),
            reaction: fields.decode(String.self, forKey: .reaction),
            chance: fields.decode(Int.self, forKey: .chance)
        )
    }

    package func encode(to encoder: Encoder) throws {
        var fields = encoder.container(keyedBy: CodingKeys.self)
        try fields.encode(userID, forKey: .user)
        try fields.encode(reaction.stored, forKey: .reaction)
        try fields.encode(chance, forKey: .chance)
    }
}

extension TallyDefinition: Codable {
    private enum CodingKeys: String, CodingKey {
        case name, words, reaction, header, cooldownSeconds = "cooldown_s", skipURLs = "skip_urls"
        case topic, topicThreshold = "topic_threshold"
    }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        try self.init(
            name: fields.decode(String.self, forKey: .name),
            words: fields.decode([MatchTerm].self, forKey: .words),
            reaction: fields.decode(String.self, forKey: .reaction),
            header: fields.decode(String.self, forKey: .header),
            cooldownSeconds: fields.decode(Int.self, forKey: .cooldownSeconds),
            skipURLs: fields.decode(Bool.self, forKey: .skipURLs),
            topic: fields.contains(.topic) ? fields.decode([String].self, forKey: .topic) : [],
            topicThreshold: fields.contains(.topicThreshold) ? fields.decode(Int.self, forKey: .topicThreshold) : Self.defaultTopicThreshold
        )
    }

    package func encode(to encoder: Encoder) throws {
        var fields = encoder.container(keyedBy: CodingKeys.self)
        try fields.encode(name, forKey: .name)
        try fields.encode(words, forKey: .words)
        try fields.encode(reaction.stored, forKey: .reaction)
        try fields.encode(header, forKey: .header)
        try fields.encode(cooldownSeconds, forKey: .cooldownSeconds)
        try fields.encode(skipURLs, forKey: .skipURLs)
        try fields.encode(topic, forKey: .topic)
        try fields.encode(topicThreshold, forKey: .topicThreshold)
    }
}
