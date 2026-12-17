import Foundation
import TOMLDecoder

package struct TransferError: Error, CustomStringConvertible, Sendable {
    package let problems: [String]
    package init(_ problems: [String]) { self.problems = problems }
    package init(_ message: String) { self.problems = [message] }
    package var description: String { problems.joined(separator: "\n") }
}

/// Portable values are kept distinct from SQLite's Codable schema. In particular, imported
/// rules get file defaults, and a snowflake never passes through a floating-point value.
package enum SettingsFile {
    package static let limit = 256 << 10

    package static func export(store: GuildStore, guild: UInt64) async throws -> Data {
        try await store.editConfiguration(for: guild, apply: false) { settings, tallies in
            try encode(settings, tallies)
        }
    }

    package static func exportWithData(store: GuildStore, guild: UInt64, includeDossiers: Bool, now: Date) async throws
        -> (settings: Data, data: Data) {
        let snapshot = try await store.activitySnapshot(for: guild, includeDossiers: includeDossiers, now: now)
        return try (encode(snapshot.settings, snapshot.tallies), snapshot.data.encode())
    }

    static func encode(_ settings: GuildSettings, _ tallies: TallyDefinitions) throws -> Data {
        let ids = settings.channels + settings.dossierChannels + settings.exclusions.map(\.target.id) + settings.reactions.map(\.userID)
            + [settings.trackingSticker ?? 0]
        guard ids.allSatisfy({ $0 <= Int64.max }) else {
            throw TransferError("An ID exceeds the signed 64-bit TOML integer limit.")
        }
        let lines = fields(settings, tallies).map { "\($0.key) = \($0.value)\n" }
        let data = Data(lines.joined().utf8)
        guard data.count <= limit else { throw TransferError("Settings are \(data.count) bytes. The limit is \(limit).") }
        return data
    }

    private static func quote(_ text: String) -> String {
        var output = "\""
        for scalar in text.unicodeScalars {
            switch scalar {
            case "\"": output += "\\\""
            case "\\": output += "\\\\"
            case "\n": output += "\\n"
            case "\r": output += "\\r"
            case "\t": output += "\\t"
            default:
                if scalar.value < 32 || scalar.value == 127 {
                    output += String(format: "\\u%04X", scalar.value)
                } else {
                    output.unicodeScalars.append(scalar)
                }
            }
        }
        return output + "\""
    }

    static func fields(_ settings: GuildSettings, _ tallies: TallyDefinitions) -> [(key: String, value: String)] {
        func array(_ entries: [String]) -> String { "[" + entries.joined(separator: ", ") + "]" }
        func strings(_ entries: [String]) -> String { array(entries.map(quote)) }
        func words(_ terms: [MatchTerm]) -> String {
            let word = strings(terms.filter { $0.mode == .word }.map(\.text))
            let substring = strings(terms.filter { $0.mode == .substring }.map(\.text))
            return "{ word = \(word), substring = \(substring) }"
        }
        let rules = settings.embedFixes.map { rule in
            // The import syntax strips one leading www. Preserve an actual www-scoped rule.
            let site = rule.site.hasPrefix("www.") ? "www." + rule.site : rule.site
            return "{ site = \(quote(site)), host = \(quote(rule.host)), keep_query = \(rule.keepQuery), upload = \(rule.upload) }"
        }
        let reactions = settings.reactions.map {
            "{ user = \($0.userID), reaction = \(quote($0.reaction.stored)), chance = \($0.chance) }"
        }
        let exclusions = settings.exclusions.map { item in
            let key = switch item.target { case .user: "user"; case .role: "role" }
            let features = ExclusionFeature.allCases.filter(item.features.contains)
            return "{ \(key) = \(item.target.id), features = \(strings(features.map(\.rawValue))) }"
        }
        let examples = settings.dossierExamples.map {
            "{ interest = \(quote($0.interest)), examples = \(strings($0.examples)) }"
        }
        let interestReactions = settings.dossierReactions.map {
            "{ interest = \(quote($0.interest)), reaction = \(quote($0.reaction)) }"
        }
        let definitions = tallies.all.map { tally in
            let omitTopic = tally.topic.isEmpty && tally.topicThreshold == TallyDefinition.defaultTopicThreshold
            let topic = omitTopic ? "" : ", topic = \(strings(tally.topic)), topic_threshold = \(tally.topicThreshold)"
            return "{ name = \(quote(tally.name)), reaction = \(quote(tally.reaction.stored)), header = \(quote(tally.header)), "
                + "cooldown = \(tally.cooldownSeconds), skip_urls = \(tally.skipURLs), words = \(words(tally.words))\(topic) }"
        }
        return [
            ("format", "1"), ("enabled", String(settings.enabled)),
            ("base_chance", String(settings.baseChance)), ("escalation", String(settings.escalation)),
            ("max_chance", String(settings.maxChance)), ("random_chance", String(settings.randomChance)),
            ("random_word_chance", String(settings.randomWordChance)), ("random_mode", quote(settings.randomMode.rawValue)),
            ("bypass_prefix", quote(settings.bypassPrefix)), ("words", words(settings.words)),
            ("styles", strings(settings.styles)), ("channel_mode", quote(settings.channelMode.rawValue)),
            ("channels", array(settings.channels.sorted().map(String.init))), ("channels_cover", quote(settings.channelsCover.rawValue)),
            ("tallies_enabled", String(settings.talliesEnabled)), ("embeds_enabled", String(settings.embedsEnabled)),
            ("embeds_mode", quote(settings.embedsMode.rawValue)), ("tracking_mode", quote(settings.trackingMode.rawValue)),
            ("tracking_sticker", String(settings.trackingSticker ?? 0)),
            ("tracking_sticker_chance", String(settings.trackingStickerChance)),
            ("tracking_sticker_cooldown", String(settings.trackingStickerCooldown)), ("embed_fixes", array(rules)),
            ("reactions", array(reactions)), ("reactions_enabled", String(settings.reactionsEnabled)),
            ("exclusions", array(exclusions)), ("dossiers_enabled", String(settings.dossiersEnabled)),
            ("dossier_interests", strings(settings.dossierInterests)), ("dossier_examples", array(examples)),
            ("dossier_reactions", array(interestReactions)), ("dossier_channels", array(settings.dossierChannels.sorted().map(String.init))),
            ("tallies", array(definitions)),
        ]
    }

    static func parse(_ bytes: Data) throws -> TOMLTable {
        guard bytes.count <= limit else { throw TransferError("Settings are \(bytes.count) bytes. The limit is \(limit).") }
        do {
            let document = try TOMLTable(source: bytes)
            // Force validation even for unknown fields. TOMLDecoder otherwise parses values lazily.
            _ = try Dictionary<String, Any>(document)
            return document
        } catch {
            throw TransferError("Could not read a valid UTF-8 TOML document. \(error)")
        }
    }
}
