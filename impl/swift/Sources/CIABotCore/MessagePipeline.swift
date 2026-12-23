import Foundation

/// Each failed Discord request logs its operation and target before throwing.
package protocol MessageEffects: Sendable {
    func upload(channelID: UInt64, messageID: UInt64, video: Video) async throws
    func reply(channelID: UInt64, messageID: UInt64, content: String) async throws
    func suppress(channelID: UInt64, messageID: UInt64, flags: UInt64) async throws
    func sticker(channelID: UInt64, messageID: UInt64, stickerID: UInt64) async throws
    func react(channelID: UInt64, messageID: UInt64, emoji: String) async throws
}

package struct MessagePipeline: Sendable {
    private let store: GuildStore
    private let effects: any MessageEffects
    private let replay: @Sendable (GatewayMessage, String) async -> ReplayOutcome
    private let diagnostic: @Sendable (String) -> Void
    private let draw: @Sendable (Int) -> Int
    private let fakeQuery: @Sendable (String) -> String
    private let fetcher: (any VideoFetcher)?
    private let topicModel: TopicScoring
    private let stickers = StickerHistory()

    package init(
        store: GuildStore, effects: any MessageEffects,
        replay: @escaping @Sendable (GatewayMessage, String) async -> ReplayOutcome,
        diagnostic: @escaping @Sendable (String) -> Void,
        fetcher: (any VideoFetcher)? = nil,
        topicModel: TopicScoring = .off,
        draw: @escaping @Sendable (Int) -> Int = { Int.random(in: 0..<$0) },
        fakeQuery: @escaping @Sendable (String) -> String = { FakeQuery.apply(to: $0) }
    ) {
        self.store = store
        self.effects = effects
        self.replay = replay
        self.diagnostic = diagnostic
        self.draw = draw
        self.fakeQuery = fakeQuery
        self.fetcher = fetcher
        self.topicModel = topicModel
    }

    package func handle(_ message: GatewayMessage, settings: GuildSettings, eligibility: MessageEligibility) async {
        let model = topicModel.state == .ready ? topicModel : .off
        var consent: DossierEnlistment?
        if eligibility.canRecord {
            do {
                if let token = try await store.enlistment(for: message.guildID, user: message.authorID),
                   eligibility.originalConsent == nil || eligibility.originalConsent == token,
                   message.timestamp >= token.enlistedAt {
                    consent = token
                }
            }
            catch { diagnostic("Could not check dossier consent for guild \(message.guildID).") }
        }
        // Tally the text as submitted, even if the author changed it while delivery was queued.
        let tallies = eligibility.canTally ? await recordTallies(for: message, model: model) : []
        var delivery: Delivery?
        var censored: String?
        if message.isCurrent(), eligibility.canRedact {
            let ranking = settings.randomMode == .keywords ? model : TopicScoring.off
            let result = await ranking.perform { [draw] in
                Redaction.apply(
                    to: message.content, using: Matcher(terms: settings.words),
                    chances: .init(base: settings.baseChance, escalation: settings.escalation, max: settings.maxChance),
                    randomChance: settings.randomChance, randomWordChance: settings.randomWordChance,
                    styles: settings.styles, topicModel: ranking.isConfigured ? ranking : nil, draw: draw
                )
            }
            if result.changed { censored = result.text }
        }

        if message.isCurrent() {
            let rules = eligibility.canFixEmbeds ? try? EmbedRules(settings.embedFixes, trackingMode: settings.trackingMode) : nil
            delivery = await deliver(message, censored: censored, rules: rules, settings: settings)
        }
        let interestReaction: InterestReaction?
        if let consent {
            let redacted = censored != nil && delivery != nil && delivery?.target != message.messageID
            interestReaction = await recordDossier(consent, message: message, settings: settings, redacted: redacted, model: model)
        } else {
            interestReaction = nil
        }
        guard let delivery, message.canTarget(delivery.target) else { return }
        // Keep uploads, residual links, suppression, stickers and reactions ordered for this survivor.
        if case let .deferred(schedule) = message.videoDelivery, settings.embedsMode == .reply,
           message.canSendReplies, message.permissions.embedLinks, message.permissions.attachFiles,
           fetcher != nil, delivery.reply?.candidates.contains(where: { $0.fetchURL != nil }) == true {
            let watch = delivery.reply?.hasTrackingJunk == true && settings.trackingSticker != nil
                && settings.trackingStickerCooldown > 0
            if watch { await stickers.watch(message, cooldown: settings.trackingStickerCooldown) }
            schedule {
                await finish(delivery, message: message, settings: settings, eligibility: eligibility, tallies: tallies, interestReaction: interestReaction)
                if watch { await stickers.unwatch(message) }
            }
        } else {
            await finish(delivery, message: message, settings: settings, eligibility: eligibility, tallies: tallies, interestReaction: interestReaction)
        }
    }

    private func finish(_ delivery: Delivery, message: GatewayMessage, settings: GuildSettings,
                        eligibility: MessageEligibility, tallies: [ReactionValue], interestReaction: InterestReaction?) async {
        let survivor = delivery.target
        if let fix = delivery.reply {
            await sendReply(fix, settings: settings, on: survivor, message: message)
        }
        guard message.canTarget(survivor), !Task.isCancelled else { return }
        do {
            let personal = try eligibility.canReact
                ? UserReactionRules(settings.reactions).selected(for: message.authorID, tallies: tallies, draw: draw) : []
            let reactions = tallies + personal
            guard !reactions.isEmpty || interestReaction != nil else { return }
            guard message.permissions.addReactions else {
                diagnostic("Missing Add Reactions for message \(message.messageID).")
                return
            }
            for reaction in reactions {
                for emoji in reaction.reactions {
                    guard message.canTarget(survivor) else { return }
                    do { try await effects.react(channelID: message.channelID, messageID: survivor, emoji: emoji) }
                    catch { break } // A failed letter stops this word. Later rules still run.
                }
            }
            if let interestReaction, !interestReaction.value.isSpelling || !reactions.contains(where: \.isSpelling) {
                await sendDossierReaction(interestReaction, message: message, on: survivor)
            }
        } catch {
            diagnostic("Invalid stored message rules for guild \(message.guildID).")
        }
    }

    private struct InterestReaction: Sendable {
        let consent: DossierEnlistment
        let interest: String
        let value: ReactionValue
    }

    private func recordDossier(_ token: DossierEnlistment, message: GatewayMessage, settings: GuildSettings,
                               redacted: Bool, model: TopicScoring) async -> InterestReaction? {
        let result = await model.perform {
            DossierInterests.classify(TopicText(message.content), custom: settings.dossierInterests,
                                     examples: settings.dossierExamples, model: model)
        }
        var replyAuthor: UInt64?
        if case .user(let id) = message.reply?.author { replyAuthor = UInt64(id) }
        do {
            let recordedSettings = try await store.recordedDossierSettings(
                token, at: message.timestamp, channel: message.parentID ?? message.channelID, replyAuthor: replyAuthor,
                redacted: redacted, scored: result.scored, interest: result.interest, messageID: message.messageID
            ) { latest in
                MessageEligibility.evaluate(message, settings: latest, now: message.timestamp)?.canRecord == true
            }
            guard let interest = result.interest, let entry = recordedSettings?.dossierReaction(for: interest) else { return nil }
            return try InterestReaction(consent: token, interest: interest, value: ReactionValue(entry.reaction))
        } catch {
            diagnostic("Could not record dossier totals for guild \(message.guildID).")
            return nil
        }
    }

    private func sendDossierReaction(_ reaction: InterestReaction, message: GatewayMessage, on target: UInt64) async {
        for emoji in reaction.value.reactions {
            guard message.canTarget(target), !Task.isCancelled else { return }
            do {
                let allowed = try await store.permitsDossierReaction(
                    reaction.value, for: reaction.interest, consent: reaction.consent
                ) { latest in
                    MessageEligibility.evaluate(message, settings: latest, now: message.timestamp)?.canRecord == true
                }
                guard allowed, message.canTarget(target), !Task.isCancelled else { return }
            } catch {
                diagnostic("Could not check dossier reaction for guild \(message.guildID).")
                return
            }
            do { try await effects.react(channelID: message.channelID, messageID: target, emoji: emoji) }
            catch { return } // A failed letter stops this word.
        }
    }

    private func recordTallies(for message: GatewayMessage, model: TopicScoring) async -> [ReactionValue] {
        var reactions: [ReactionValue] = []
        do {
            let snapshot = try await store.tallySnapshot(for: message.guildID)
            let matches = await model.perform {
                snapshot.definitions.matching(in: message.content, topicModel: model)
            }
            for tally in matches {
                do {
                    let match = try await store.recordMatch(
                        tally.name, for: message.guildID, originalAuthorID: message.authorID, at: message.timestamp,
                        matchedIn: snapshot, messageID: message.messageID
                    )
                    reactions.append(match.reaction)
                } catch GuildStore.StoreError.unknownTally {
                    // The matched tally was deleted while scoring the message.
                    continue
                } catch {
                    diagnostic("Could not count tally \(tally.name) for message \(message.messageID).")
                }
            }
        } catch {
            diagnostic("Could not load tallies for guild \(message.guildID).")
        }
        return reactions
    }

    private struct Delivery: Sendable {
        let target: UInt64
        let reply: EmbedContent.Message?
    }

    /// A nil result means both the original and the replay may remain. Stop all effects that need a survivor.
    private func deliver(
        _ message: GatewayMessage, censored: String?, rules: EmbedRules?, settings: GuildSettings
    ) async -> Delivery? {
        var survivor = message.messageID
        var censoredFallback = censored
        if settings.embedsMode == .replace, message.canReplace, let rules,
            let fixed = EmbedContent(censored ?? message.content, rules: rules).replacement(fakingQuery: fakeQuery)
        {
            switch await post(fixed.text, for: message) {
            case let .replaced(messageID):
                await sendSticker(for: fixed, settings: settings, on: messageID, message: message)
                return Delivery(target: messageID, reply: nil)
            case let .original(_, reason):
                switch reason {
                case .tooLong, .postFailed: break
                case .missingPermissions, .rolledBack: censoredFallback = nil
                }
            case let .cleanupFailed(originalID, replayID):
                reportCleanup(originalID, replayID)
                return nil
            case .unconfirmedPost, .unconfirmedDelete, .sourceChanged:
                return nil
            }
        }

        if let censoredFallback {
            switch await post(censoredFallback, for: message) {
            case let .replaced(messageID): survivor = messageID
            case let .original(messageID, _): survivor = messageID
            case let .cleanupFailed(originalID, replayID):
                reportCleanup(originalID, replayID)
                return nil
            case .unconfirmedPost, .unconfirmedDelete, .sourceChanged:
                return nil
            }
        }
        let reply = rules.flatMap { EmbedContent(message.content, rules: $0).reply(fakingQuery: fakeQuery) }
        return Delivery(target: survivor, reply: reply)
    }

    private func post(_ text: String, for message: GatewayMessage) async -> ReplayOutcome {
        switch ReplayText.format(text, replyingTo: message.reply) {
        case let .body(body): return await replay(message, body)
        case .overLimit:
            diagnostic("Replay for message \(message.messageID) exceeded the character limit.")
            return .original(messageID: message.messageID, reason: .tooLong)
        }
    }

    private func reportCleanup(_ original: UInt64, _ replay: UInt64) {
        diagnostic("Replay cleanup failed for original \(original) and replay \(replay).")
    }

    private func sendReply(
        _ fix: EmbedContent.Message, settings: GuildSettings, on target: UInt64, message: GatewayMessage
    ) async {
        guard message.canTarget(target) else { return }
        guard message.canSendReplies, message.permissions.embedLinks else {
            diagnostic("Cannot send an embed reply to message \(target): \(message.canSendReplies ? "missing Embed Links" : "missing channel send permission").")
            return
        }
        let limit = Video.limit(boostTier: message.boostTier)
        var replies = [String]()
        var complete = true
        var delivered = false
        for candidate in fix.candidates {
            guard message.canTarget(target), !Task.isCancelled else { return }
            if settings.embedsMode == .reply, let url = candidate.fetchURL {
                if !message.permissions.attachFiles {
                    diagnostic("Missing Attach Files for message \(target). Using the fixed link.")
                } else if case .linksOnly = message.videoDelivery {
                    // Capacity is reserved by other deliveries. Keep this link in the normal reply.
                } else if let fetcher {
                    do {
                        let video = try await fetcher.fetch(url, limit: limit)
                        guard message.canTarget(target), !Task.isCancelled else { return }
                        if !video.bytes.isEmpty, video.bytes.count <= limit {
                            try await effects.upload(channelID: message.channelID, messageID: target, video: video)
                            delivered = true
                            continue
                        }
                    } catch {
                        diagnostic("Video unavailable or upload failed for message \(target). Using the fixed link.")
                    }
                }
            }
            // An unchanged short link has no useful text fallback. Leave its original preview alone.
            guard let link = candidate.fallback else {
                complete = false
                continue
            }
            let length = link.unicodeScalars.count
            guard length <= ReplayText.maxLength else {
                diagnostic("Fixed link for message \(target) exceeded the character limit.")
                complete = false
                continue
            }
            if let last = replies.last, last.unicodeScalars.count + 1 + length <= ReplayText.maxLength {
                replies[replies.count - 1] += "\n" + link
            } else {
                replies.append(link)
            }
        }

        // Each batch keeps whole links in source order. Only hide previews if every fix went out.
        for reply in replies {
            guard message.canTarget(target), !Task.isCancelled else { return }
            do {
                try await effects.reply(channelID: message.channelID, messageID: target, content: reply)
                delivered = true
            } catch { complete = false }
        }
        guard delivered, message.canTarget(target), !Task.isCancelled else { return }
        if complete && fix.suppressPreviews {
            if message.permissions.manageMessages {
                let flags = target == message.messageID ? message.flags : 0
                try? await effects.suppress(channelID: message.channelID, messageID: target, flags: flags)
            } else {
                diagnostic("Missing Manage Messages to suppress previews on message \(target).")
            }
        }
        await sendSticker(for: fix, settings: settings, on: target, message: message)
    }

    private func sendSticker(
        for fix: EmbedContent.Message, settings: GuildSettings, on target: UInt64, message: GatewayMessage
    ) async {
        guard fix.hasTrackingJunk, let stickerID = settings.trackingSticker else { return }
        guard message.canTarget(target) else { return }
        guard message.canSendReplies else {
            diagnostic("Missing permission to send a tracking sticker to message \(target).")
            return
        }
        guard await stickers.reserve(message, cooldown: settings.trackingStickerCooldown) else { return }
        guard message.canTarget(target), draw(100) < settings.trackingStickerChance else {
            await stickers.complete(message, sent: false)
            return
        }
        do {
            try await effects.sticker(channelID: message.channelID, messageID: target, stickerID: stickerID)
            await stickers.complete(message, sent: true)
        } catch { await stickers.complete(message, sent: false) }
    }
}

/// A slow video can finish while another message from this author is sending a sticker.
actor StickerHistory {
    private struct Key: Hashable { let guild, author: UInt64 }
    private var dates: [Key: Date] = [:]
    private var lastPrune: Date?

    private var sending: [Key: [UInt64: Date]] = [:]
    private struct Window {
        let key: Key
        let time: Date
        let cooldown: Int
        var blocked = false

        func contains(_ date: Date) -> Bool { abs(time.timeIntervalSince(date)) < Double(cooldown) }
    }
    // Keep only one window per deferred video. A newer success may otherwise replace
    // a nearby sticker time before the delayed message gets its turn.
    private var waiting: [UInt64: Window] = [:]

    func watch(_ message: GatewayMessage, cooldown: Int) {
        let key = Key(guild: message.guildID, author: message.authorID)
        var window = Window(key: key, time: message.timestamp, cooldown: cooldown)
        if let last = dates[key] { window.blocked = window.contains(last) }
        waiting[message.messageID] = window
    }

    func unwatch(_ message: GatewayMessage) { waiting[message.messageID] = nil }

    func reserve(_ message: GatewayMessage, cooldown: Int) -> Bool {
        let key = Key(guild: message.guildID, author: message.authorID)
        if cooldown > 0 {
            let window = waiting[message.messageID] ?? Window(key: key, time: message.timestamp, cooldown: cooldown)
            guard !window.blocked, sending[key]?.values.contains(where: window.contains) != true else { return false }
            if let last = dates[key], window.contains(last) { return false }
        }
        sending[key, default: [:]][message.messageID] = message.timestamp
        return true
    }

    func complete(_ message: GatewayMessage, sent: Bool) {
        let key = Key(guild: message.guildID, author: message.authorID)
        sending[key]?[message.messageID] = nil
        if sending[key]?.isEmpty == true { sending[key] = nil }
        guard sent else { return }
        for (id, window) in waiting where window.key == key && window.contains(message.timestamp) {
            waiting[id]?.blocked = true
        }
        if lastPrune.map({ message.timestamp.timeIntervalSince($0) >= 86400 }) ?? true {
            dates = dates.filter { message.timestamp.timeIntervalSince($0.value) < 7 * 86400 }
            lastPrune = message.timestamp
        }
        dates[key] = max(dates[key] ?? message.timestamp, message.timestamp)
    }
}

private extension GatewayMessage {
    func canTarget(_ target: UInt64) -> Bool {
        target == messageID ? isCurrent() : replayIsPresent(target)
    }

    var canSendReplies: Bool {
        parentID == nil ? permissions.sendMessages : permissions.sendMessagesInThreads
    }
}
