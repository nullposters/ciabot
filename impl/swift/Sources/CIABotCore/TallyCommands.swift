package enum TallyCommands {
    package static func handle(_ request: CommandRequest, store: GuildStore,
                               deferBoard: @Sendable () async throws -> Void = {},
                               memberRoles: @Sendable (UInt64) async -> Set<UInt64>? = { _ in nil }) async throws -> CommandResponse {
        guard request.isTallyManagement || request.isLeaderboard else {
            throw CommandInputError("Unknown tally command.")
        }
        let name = (request.string("tally") ?? "").trimmingUnicodeWhitespace().lowercased()
        let guildID = request.guildID
        if request.focused == "tally" {
            let tallies = try await store.tallies(for: guildID)
            let names = tallies.all.map(\.name).filter { name.isEmpty || $0.contains(name) }.sorted()
            return .suggestions(names.map { CommandChoice(name: $0, value: $0) })
        }
        do {
            if request.isLeaderboard {
                let settings = try await store.settings(for: guildID)
                let candidates = try await store.rankedCandidates(name, for: guildID)
                let exclusions = settings.exclusions.filter { $0.features.contains(.tallies) }
                let users = Set(exclusions.compactMap { if case .user(let id) = $0.target { id } else { nil as UInt64? } })
                let roles = Set(exclusions.compactMap { if case .role(let id) = $0.target { id } else { nil as UInt64? } })
                let eligible = candidates.entries.lazy.filter { !users.contains($0.userID) }.prefix(30)
                var entries: [(UInt64, UInt64)] = []
                if !roles.isEmpty && !eligible.isEmpty { try await deferBoard() }
                for candidate in eligible {
                    if !roles.isEmpty {
                        guard let current = await memberRoles(candidate.userID), roles.isDisjoint(with: current) else { continue }
                    }
                    entries.append(candidate)
                    if entries.count == 10 { break }
                }
                let board = TallyLeaderboard(tally: candidates.tally, entries: entries)
                return .reply(board.content, for: request)
            }
            switch request.path {
            case ["tally", "list"]:
                let tallies = try await store.tallies(for: guildID)
                let listing = tallies.all.map(summary).joined(separator: "\n")
                return .reply(listing.isEmpty ? "No tallies yet." : listing, for: request, filename: "tallies.txt")
            case ["tally", "create"]:
                let created = try await create(request, store: store)
                return .reply("Created tally \(created.name).", for: request)
            case ["tally", "delete"]:
                try await store.deleteTally(name, for: guildID)
                return .reply("Deleted \(name) and its counts.", for: request)
            case ["tally", "reset"]:
                try await store.resetTally(name, for: guildID)
                return .reply("Cleared the counts for \(name).", for: request)
            default:
                let confirmation: String = try await store.updateTally(name, for: guildID) { previous in
                    try edit(previous, with: request)
                }
                return .reply(confirmation, for: request)
            }
        } catch GuildStore.StoreError.unknownTally {
            throw CommandInputError("That tally doesn't exist in this server. Use `/\(request.commandName)-admin tally list` to see its tallies.")
        }
    }

    private static func create(_ request: CommandRequest, store: GuildStore) async throws -> TallyDefinition {
        let name = (request.string("name") ?? "").trimmingUnicodeWhitespace().lowercased()
        let reaction = request.string("reaction") ?? ""
        var problems: [String] = []
        if name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) == nil {
            problems.append("A tally name needs 1–32 letters a–z, digits, hyphens or underscores.")
        }
        var skipped: [String] = []
        let words = addingWords(from: request, to: [], skipped: &skipped, problems: &problems)
        if let problem = reactionProblem(reaction) { problems.append(problem) }
        // Report collection limits alongside invalid fields. The insert rechecks both conditions under its write lock.
        let existing = try await store.tallies(for: request.guildID)
        if existing.all.contains(where: { $0.name == name }) { problems.append("A tally named \(name) already exists.") }
        if existing.all.count >= 25 { problems.append("A server can have at most 25 tallies.") }
        if !problems.isEmpty { throw CommandInputError(problems.joined(separator: "\n")) }
        let tally = try TallyDefinition(name: name, words: words, reaction: reaction)
        do {
            try await store.createTally(tally, for: request.guildID)
        } catch TallyDefinitions.ValidationError.duplicateName {
            throw CommandInputError("A tally named \(name) already exists.")
        } catch TallyDefinitions.ValidationError.tooManyTallies {
            throw CommandInputError("A server can have at most 25 tallies.")
        }
        return tally
    }

    private static func edit(_ previous: TallyDefinition, with request: CommandRequest) throws -> (TallyDefinition, String) {
        var words = previous.words
        var reaction = previous.reaction.stored
        var header = previous.header
        var cooldown = previous.cooldownSeconds
        var skipURLs = previous.skipURLs
        var problems: [String] = []
        var skipped: [String] = []
        switch request.path {
        case ["tally", "words-add"]:
            words = addingWords(from: request, to: words, skipped: &skipped, problems: &problems)
        case ["tally", "words-remove"]:
            let removals = wordList(request)
            if removals.isEmpty { problems.append("Give at least one word to remove.") }
            for term in removals {
                if let index = words.firstIndex(where: { $0.normalizedScalars == term.normalizedScalars }) {
                    words.remove(at: index)
                } else {
                    problems.append("“\(term.text)” isn't a word in this tally.")
                }
            }
            if words.isEmpty { problems.append("A tally needs at least one word. Use `/\(request.commandName)-admin tally delete` to remove the tally.") }
        case ["tally", "reaction"]:
            reaction = request.string("reaction") ?? ""
            if let problem = reactionProblem(reaction) { problems.append(problem) }
        case ["tally", "header"]:
            header = (request.string("text") ?? "").trimmingUnicodeWhitespace()
            if header.unicodeScalars.count > 200 { problems.append("A leaderboard header can have at most 200 characters.") }
        case ["tally", "cooldown"]:
            do { cooldown = try CommandDuration.parseCooldown(request.string("duration") ?? "") }
            catch { problems.append(error.description) }
        case ["tally", "skip-urls"]:
            guard let enabled = request.boolean("enabled") else { throw CommandInputError("Choose whether to skip URLs.") }
            skipURLs = enabled
        default:
            throw CommandInputError("Unknown tally command.")
        }
        if !problems.isEmpty { throw CommandInputError(problems.joined(separator: "\n")) }
        let updated = try TallyDefinition(
            name: previous.name, words: words, reaction: reaction, header: header,
            cooldownSeconds: cooldown, skipURLs: skipURLs
        )
        var message = confirmation(for: updated, path: request.path)
        if !skipped.isEmpty { message += " Already listed: \(skipped.joined(separator: ", "))." }
        return (updated, message)
    }

    private static func reactionProblem(_ reaction: String) -> String? {
        do {
            _ = try ReactionValue(reaction)
            return nil
        } catch {
            return error.description
        }
    }

    private static func wordList(_ request: CommandRequest, mode: MatchMode = .word) -> [MatchTerm] {
        let input = request.string("words") ?? ""
        return input.unicodeScalars.split(separator: ",").compactMap { part in
            let text = MatchTerm.cleanedText(String(part))
            return text.isEmpty ? nil : MatchTerm(text: text, mode: mode)
        }
    }

    private static func addingWords(
        from request: CommandRequest, to existing: [MatchTerm], skipped: inout [String], problems: inout [String]
    ) -> [MatchTerm] {
        let mode: MatchMode
        do {
            mode = try MatchMode.parse(request.string("match"))
        } catch {
            problems.append("Choose word or substring for the match mode.")
            mode = .word
        }
        let additions = wordList(request, mode: mode)
        if additions.isEmpty { problems.append("Give at least one word to add.") }
        let listed = Set(existing.map(\.normalizedScalars))
        var seen: Set<[Unicode.Scalar]> = []
        var words = existing
        for (index, term) in additions.enumerated() {
            if term.text.unicodeScalars.count > 100 { problems.append("Word \(index + 1) exceeds 100 characters.") }
            if listed.contains(term.normalizedScalars) {
                skipped.append(term.text)
            } else if seen.insert(term.normalizedScalars).inserted {
                words.append(term)
            } else {
                problems.append("“\(term.text)” is a duplicate word.")
            }
        }
        if words.count > 50 { problems.append("A tally can have at most 50 words.") }
        if !skipped.isEmpty, words.count == existing.count || !problems.isEmpty {
            problems.append("Already listed: \(skipped.joined(separator: ", ")).")
        }
        return words
    }

    private static func summary(_ tally: TallyDefinition) -> String {
        let words = tally.words.map { $0.mode == .substring ? "\($0.text) (substring)" : $0.text }
        var parts = [tally.name, tally.reaction.stored, words.joined(separator: ", ")]
        if tally.cooldownSeconds > 0 { parts.append("cooldown \(tally.cooldownSeconds)s") }
        if tally.skipURLs { parts.append("skips URLs") }
        return parts.joined(separator: " · ")
    }

    private static func confirmation(for tally: TallyDefinition, path: [String]) -> String {
        switch path {
        case ["tally", "reaction"]: "\(tally.name) now reacts with \(tally.reaction.stored)."
        case ["tally", "header"]: tally.header.isEmpty ? "Cleared the leaderboard header for \(tally.name)." : "Saved the leaderboard header for \(tally.name)."
        case ["tally", "cooldown"]: tally.cooldownSeconds == 0 ? "Turned off the cooldown for \(tally.name)." : "Set the cooldown for \(tally.name) to \(tally.cooldownSeconds)s."
        case ["tally", "skip-urls"]: tally.skipURLs ? "\(tally.name) now skips messages with URLs." : "\(tally.name) now counts messages with URLs."
        default: "Saved the words for \(tally.name) (\(tally.words.count) total)."
        }
    }
}
