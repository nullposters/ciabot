import Foundation
import TOMLDecoder

package struct GuildInventory: Sendable {
    package let channels, roles, stickers: Set<UInt64>

    package init(channels: Set<UInt64>, roles: Set<UInt64>, stickers: Set<UInt64>) {
        self.channels = channels
        self.roles = roles
        self.stickers = stickers
    }
}

package struct SettingsImport: Sendable {
    package struct Result: Sendable {
        package let changes, ignored, skipped: [String]
    }
    private let document: TOMLTable

    package init(_ bytes: Data) throws { document = try SettingsFile.parse(bytes) }

    /// Only look up IDs supplied by the file. Invalid arrays still get the full validation report in process.
    package var requestedChannels: Set<UInt64> {
        var ids = Set<UInt64>()
        for (key, limit) in [("channels", 500), ("dossier_channels", 50)] {
            guard let values = try? document.array(forKey: key), values.count <= limit else { continue }
            for index in 0..<values.count {
                if let value = try? values.integer(atIndex: index), value > 0 { ids.insert(UInt64(value)) }
            }
        }
        return ids
    }

    /// Preflight only constraints that can be verified without replaying earlier settings events.
    func syncRequestedChannels(guild: UInt64) -> Set<UInt64>? {
        guard (try? document.integer(forKey: "format")) == 1, var tallies = try? TallyDefinitions([]) else { return nil }
        var settings = GuildSettings.defaults
        // Omitted counterparts can inherit any valid value. Replay checks them against the actual settings.
        settings.baseChance = 0
        settings.maxChance = 100
        settings.channelMode = .allow
        guard (try? readSettings(guild: guild, settings: &settings, tallies: &tallies)) != nil else { return nil }
        return Set(settings.channels).union(settings.dossierChannels)
    }

    package func process(store: GuildStore, guild: UInt64, inventory: GuildInventory?, apply: Bool) async throws -> Result {
        guard let inventory else { throw TransferError("Could not verify this server’s channels, roles and stickers.") }
        return try await process(store: store, guild: guild, checking: inventory, apply: apply)
    }

    /// Only offline conformance cases omit inventory filtering.
    func process(store: GuildStore, guild: UInt64, checking inventory: GuildInventory?, apply: Bool) async throws -> Result {
        try await store.editConfiguration(for: guild, apply: apply) { settings, tallies in
            try project(guild: guild, inventory: inventory, settings: &settings, tallies: &tallies)
        }
    }

    /// Shared by moderator previews and the store's already-open sync transaction.
    func project(guild: UInt64, inventory: GuildInventory?, settings: inout GuildSettings,
                 tallies: inout TallyDefinitions) throws -> Result {
        let before = SettingsFile.fields(settings, tallies)
        let old = tallies.all.map(\.name)
        let (ignored, skippedEntries) = try readSettings(guild: guild, settings: &settings, tallies: &tallies)
        var skipped = skippedEntries

        let replacesChannels = document.contains(key: "channels")
        if let inventory {
            if replacesChannels {
                settings.channels.removeAll { id in
                    guard !inventory.channels.contains(id) else { return false }
                    skipped.append("Unknown channel \(id)")
                    return true
                }
            }
            if document.contains(key: "dossier_channels") {
                settings.dossierChannels.removeAll { id in
                    guard !inventory.channels.contains(id) else { return false }
                    skipped.append("dossier_channels: unknown channel \(id)")
                    return true
                }
            }
            if document.contains(key: "exclusions") {
                settings.exclusions.removeAll { entry in
                    guard case .role(let id) = entry.target, !inventory.roles.contains(id) else { return false }
                    skipped.append("Unknown role \(id)")
                    return true
                }
            }
            if document.contains(key: "tracking_sticker"), let id = settings.trackingSticker, !inventory.stickers.contains(id) {
                settings.trackingSticker = nil
                skipped.append("Unknown tracking sticker \(id), cleared")
            }
        }
        if settings.channels.isEmpty, replacesChannels || document.contains(key: "channel_mode") {
            settings.channelMode = .all
        }
        let after = SettingsFile.fields(settings, tallies)
        var changes: [String] = []
        for (lhs, rhs) in zip(before, after) where !lhs.value.utf8.elementsEqual(rhs.value.utf8) {
            changes.append("\(rhs.key) → \(rhs.value)")
        }
        let names = Set(tallies.all.map(\.name))
        for name in old where !names.contains(name) {
            changes.append("Delete tally \(name) and all its counts.")
        }
        return Result(changes: changes, ignored: ignored.sorted(), skipped: skipped)
    }

    private func readSettings(guild: UInt64, settings: inout GuildSettings, tallies: inout TallyDefinitions) throws
        -> (ignored: [String], skipped: [String]) {
        let report = Diagnostics()
        Fields(table: document, prefix: "", report: report).read(&settings, &tallies)
        var skipped: [String] = []
        settings.normalizeAndValidateImport(guildID: guild, sourceRows: report.dossierRows,
                                            problems: &report.problems, skipped: &skipped)
        guard report.problems.isEmpty else { throw TransferError(report.problems) }
        return (report.ignored, skipped)
    }
}

private final class Diagnostics {
    var problems: [String] = []
    var ignored: [String] = []
    var dossierRows: [String: [Int]] = [:]
}

/// A cursor for one schema table. Sibling cursors share diagnostics, so one mistyped field
/// doesn't prevent validation of the rest of the document.
private final class Fields {
    let table: TOMLTable
    let prefix: String
    let report: Diagnostics
    private var unused: Set<String>

    init(table: TOMLTable, prefix: String, report: Diagnostics) {
        self.table = table
        self.prefix = prefix
        self.report = report
        unused = Set(table.keys)
    }

    func finish() { report.ignored += unused.map { prefix + $0 } }
    func problem(_ message: String) { report.problems.append(prefix + message) }

    private func read<T>(_ key: String, _ kind: String, required: Bool = false,
                         _ get: (String) throws -> T) -> T? {
        guard unused.remove(key) != nil else {
            if required { problem("\(key) is required.") }
            return nil
        }
        do { return try get(key) }
        catch { problem("\(key) must be \(kind)."); return nil }
    }

    func string(_ key: String, required: Bool = false) -> String? {
        read(key, "a string", required: required, table.string)
    }

    func boolean(_ key: String) -> Bool? { read(key, "a boolean", table.bool) }

    func integer(_ key: String, required: Bool = false) -> Int? {
        read(key, "an integer", required: required, table.integer).map(Int.init)
    }

    func id(_ key: String, required: Bool = false) -> UInt64? {
        guard let value = integer(key, required: required) else { return nil }
        guard let id = UInt64(exactly: value) else { problem("\(key) cannot be negative."); return nil }
        return id
    }

    func choice<T: RawRepresentable>(_ key: String, _ current: T) -> T where T.RawValue == String {
        guard let raw = string(key) else { return current }
        guard let value = T(rawValue: raw) else { problem("\(key) has an unknown value."); return current }
        return value
    }

    func array<T>(_ key: String, _ kind: String, _ get: (TOMLArray, Int) throws -> T) -> [T]? {
        guard let values = read(key, "an array", table.array) else { return nil }
        return (0..<values.count).compactMap { index in
            do { return try get(values, index) }
            catch { problem("\(key)[\(index + 1)] must be \(kind)."); return nil }
        }
    }

    func strings(_ key: String) -> [String]? { array(key, "a string") { try $0.string(atIndex: $1) } }

    func rows<T>(_ key: String, transform: (Fields) throws -> T) -> [T]? {
        array(key, "a table") { values, index in
            let table = try values.table(atIndex: index)
            // The array reader omits non-tables. Dossier values are checked later against the new interests.
            if key == "dossier_examples" || key == "dossier_reactions" {
                report.dossierRows[key, default: []].append(index + 1)
            }
            return Fields(table: table, prefix: "\(prefix)\(key)[\(index + 1)].", report: report)
        }?.compactMap { row in
            defer { row.finish() }
            do { return try transform(row) }
            catch let error as TransferError {
                for message in error.problems { row.problem(message) }
                return nil
            } catch {
                row.problem("The entry is invalid.")
                return nil
            }
        }
    }

    func words() -> [MatchTerm]? {
        guard let words = read("words", "a table", table.table) else { return nil }
        let fields = Fields(table: words, prefix: prefix + "words.", report: report)
        defer { fields.finish() }
        return [MatchMode.word, .substring].flatMap { mode in
            (fields.strings(mode.rawValue) ?? []).map { MatchTerm(text: MatchTerm.cleanedText($0), mode: mode) }
        }
    }

    func tally() throws -> TallyDefinition {
        let name = string("name", required: true)?.trimmingUnicodeWhitespace().lowercased() ?? ""
        let reaction = string("reaction", required: true) ?? ""
        var seen = Set<[UInt8]>()
        let topic = (strings("topic") ?? []).map(MatchTerm.cleanedText).filter { seen.insert(Array($0.utf8)).inserted }
        let threshold = integer("topic_threshold") ?? TallyDefinition.defaultTopicThreshold
        let terms = words() ?? []
        let header = string("header")?.trimmingUnicodeWhitespace() ?? ""
        let cooldown = integer("cooldown") ?? 0
        let skipURLs = boolean("skip_urls") ?? false
        var problems = TallyDefinition.topicProblems(topic, threshold: threshold)
        if name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) == nil {
            problems.append("name needs 1–32 letters a–z, digits, hyphens or underscores.")
        }
        if header.unicodeScalars.count > 200 { problems.append("header exceeds 200 characters.") }
        if !(0...604_800).contains(cooldown) { problems.append("cooldown must be 0–604800 seconds.") }
        if terms.isEmpty && topic.isEmpty { problems.append("Provide at least one word or topic example.") }
        if terms.count > 50 { problems.append("words allows at most 50 entries.") }
        var identities = Set<[Unicode.Scalar]>()
        for (index, term) in terms.enumerated() {
            if !(1...100).contains(term.text.unicodeScalars.count) {
                problems.append("words[\(index + 1)] must have 1–100 characters.")
            }
            if !identities.insert(term.normalizedScalars).inserted {
                problems.append("words[\(index + 1)] is a duplicate.")
            }
        }
        do { _ = try ReactionValue(reaction) }
        catch { problems.append("reaction is invalid. \(error)") }
        guard problems.isEmpty else { throw TransferError(problems) }
        return try TallyDefinition(name: name, words: terms, reaction: reaction, header: header,
                                   cooldownSeconds: cooldown, skipURLs: skipURLs, topic: topic, topicThreshold: threshold)
    }

    func embedRule() throws -> EmbedRule {
        let site = string("site", required: true) ?? ""
        let host = string("host", required: true) ?? ""
        let keep = boolean("keep_query") ?? false
        let upload = boolean("upload") ?? false
        var problems: [String] = []
        if (try? EmbedRule.normalizedSite(site)) == nil { problems.append("site must be a valid domain.") }
        if (try? EmbedRule.normalizedHost(host)) == nil { problems.append("host must be a valid domain.") }
        guard problems.isEmpty else { throw TransferError(problems) }
        do { return try EmbedRule(site: site, host: host, keepQuery: keep, upload: upload) }
        catch { throw TransferError("host must be outside the original site.") }
    }

    func reactionRule() throws -> UserReactionRule {
        let user = id("user", required: true) ?? 0
        let reaction = string("reaction", required: true) ?? ""
        let chance = integer("chance") ?? 100
        var problems: [String] = []
        if user == 0 { problems.append("user must be a nonzero ID.") }
        if !(1...100).contains(chance) { problems.append("chance must be 1–100.") }
        do { _ = try ReactionValue(reaction) }
        catch { problems.append("reaction is invalid. \(error)") }
        guard problems.isEmpty else { throw TransferError(problems) }
        return try UserReactionRule(userID: user, reaction: reaction, chance: chance)
    }

    func exclusion() -> Exclusion {
        let user = id("user"), role = id("role")
        if (user == nil) == (role == nil) { problem("Choose exactly one user or role.") }
        let features = strings("features")?.compactMap { name -> ExclusionFeature? in
            guard let feature = ExclusionFeature(rawValue: name) else { problem("Unknown feature \(name)."); return nil }
            return feature
        } ?? ExclusionFeature.allCases
        return Exclusion(target: user.map(ExclusionTarget.user) ?? .role(role ?? 0), features: Set(features))
    }

    func read(_ settings: inout GuildSettings, _ tallies: inout TallyDefinitions) {
        defer { finish() }
        if let version = integer("format", required: true), version != 1 { problem("format must be 1.") }
        settings.enabled = boolean("enabled") ?? settings.enabled
        settings.baseChance = integer("base_chance") ?? settings.baseChance
        settings.escalation = integer("escalation") ?? settings.escalation
        settings.maxChance = integer("max_chance") ?? settings.maxChance
        settings.randomChance = integer("random_chance") ?? settings.randomChance
        settings.randomWordChance = integer("random_word_chance") ?? settings.randomWordChance
        settings.randomMode = choice("random_mode", settings.randomMode)
        settings.bypassPrefix = string("bypass_prefix") ?? settings.bypassPrefix
        settings.words = words() ?? settings.words
        settings.styles = strings("styles") ?? settings.styles
        settings.channelMode = choice("channel_mode", settings.channelMode)
        settings.channelsCover = choice("channels_cover", settings.channelsCover)
        if let ids = array("channels", "an integer ID", { try $0.integer(atIndex: $1) }) {
            settings.channels = ids.map { UInt64(exactly: $0) ?? 0 }
        }
        if settings.channelMode == .all, !settings.channels.isEmpty { problem("channels requires allow or deny mode.") }
        settings.talliesEnabled = boolean("tallies_enabled") ?? settings.talliesEnabled
        settings.embedsEnabled = boolean("embeds_enabled") ?? settings.embedsEnabled
        settings.embedsMode = choice("embeds_mode", settings.embedsMode)
        settings.trackingMode = choice("tracking_mode", settings.trackingMode)
        if let sticker = id("tracking_sticker") { settings.trackingSticker = sticker == 0 ? nil : sticker }
        settings.trackingStickerChance = integer("tracking_sticker_chance") ?? settings.trackingStickerChance
        settings.trackingStickerCooldown = integer("tracking_sticker_cooldown") ?? settings.trackingStickerCooldown
        settings.embedFixes = rows("embed_fixes") { try $0.embedRule() } ?? settings.embedFixes
        settings.reactionsEnabled = boolean("reactions_enabled") ?? settings.reactionsEnabled
        settings.reactions = rows("reactions") { try $0.reactionRule() } ?? settings.reactions
        settings.exclusions = rows("exclusions") { $0.exclusion() } ?? settings.exclusions
        settings.dossiersEnabled = boolean("dossiers_enabled") ?? settings.dossiersEnabled
        settings.dossierInterests = strings("dossier_interests") ?? settings.dossierInterests
        settings.dossierExamples = rows("dossier_examples") { row in
            let interest = row.string("interest", required: true) ?? ""
            let examples = row.strings("examples") ?? []
            return DossierExamples(interest: interest, examples: examples)
        } ?? settings.dossierExamples
        settings.dossierReactions = rows("dossier_reactions") { row in
            let interest = row.string("interest", required: true) ?? ""
            let reaction = row.string("reaction", required: true)?.trimmingUnicodeWhitespace() ?? ""
            return DossierReaction(interest: interest, reaction: reaction)
        } ?? settings.dossierReactions
        if let ids = array("dossier_channels", "an integer ID", { try $0.integer(atIndex: $1) }) {
            settings.dossierChannels = ids.map { UInt64(exactly: $0) ?? 0 }
        }
        if let definitions = rows("tallies", transform: { try $0.tally() }) {
            do { tallies = try TallyDefinitions(definitions) }
            catch {
                switch error {
                case .tooManyTallies: problem("At most 25 tallies are allowed.")
                case .duplicateName(let name): problem("The tally name \(name) is listed twice.")
                }
            }
        }
    }
}
