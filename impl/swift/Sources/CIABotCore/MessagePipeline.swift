import Foundation

/// Each failed Discord request logs its operation and target before throwing.
package protocol MessageEffects: Sendable {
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

    package init(
        store: GuildStore, effects: any MessageEffects,
        replay: @escaping @Sendable (GatewayMessage, String) async -> ReplayOutcome,
        diagnostic: @escaping @Sendable (String) -> Void,
        draw: @escaping @Sendable (Int) -> Int = { Int.random(in: 0..<$0) },
        fakeQuery: @escaping @Sendable (String) -> String = { FakeQuery.apply(to: $0) }
    ) {
        self.store = store
        self.effects = effects
        self.replay = replay
        self.diagnostic = diagnostic
        self.draw = draw
        self.fakeQuery = fakeQuery
    }

    package func handle(_ message: GatewayMessage, settings: GuildSettings, eligibility: MessageEligibility) async {
        // Tally the text as submitted, even if the author changed it while delivery was queued.
        let tallies = await recordTallies(for: message)
        guard message.isCurrent() else { return }
        var censored: String?
        if eligibility.canRedact {
            let result = Redaction.apply(
                to: message.content, using: Matcher(terms: settings.words),
                chances: .init(base: settings.baseChance, escalation: settings.escalation, max: settings.maxChance),
                styles: settings.styles, draw: draw
            )
            if result.changed { censored = result.text }
        }

        do {
            let rules = try settings.embedsEnabled ? EmbedRules(settings.embedFixes) : nil
            guard let survivor = await deliver(message, censored: censored, rules: rules, settings: settings) else { return }
            let personal = try UserReactionRules(settings.reactions).selected(for: message.authorID, draw: draw)
            let reactions = tallies + personal
            guard !reactions.isEmpty else { return }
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
        } catch {
            diagnostic("Invalid stored message rules for guild \(message.guildID).")
        }
    }

    private func recordTallies(for message: GatewayMessage) async -> [ReactionValue] {
        var reactions: [ReactionValue] = []
        do {
            let definitions = try await store.tallies(for: message.guildID)
            for tally in definitions.matching(in: message.content) {
                do {
                    let match = try await store.recordMatch(
                        tally.name, for: message.guildID, originalAuthorID: message.authorID, at: message.timestamp
                    )
                    reactions.append(match.reaction)
                } catch {
                    diagnostic("Could not count tally \(tally.name) for message \(message.messageID).")
                }
            }
        } catch {
            diagnostic("Could not load tallies for guild \(message.guildID).")
        }
        return reactions
    }

    /// A nil result means both the original and the replay may remain. Stop all effects that need a survivor.
    private func deliver(
        _ message: GatewayMessage, censored: String?, rules: EmbedRules?, settings: GuildSettings
    ) async -> UInt64? {
        var survivor = message.messageID
        var censoredFallback = censored
        if settings.embedsMode == .replace, message.canReplace, let rules,
            let fixed = EmbedContent(censored ?? message.content, rules: rules).replacement(fakingQuery: fakeQuery)
        {
            switch await post(fixed.text, for: message) {
            case let .replaced(messageID):
                await sendSticker(for: fixed, stickerID: settings.trackingSticker, on: messageID, message: message)
                return messageID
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
        if let rules, let fix = EmbedContent(message.content, rules: rules).reply(fakingQuery: fakeQuery) {
            await sendReply(fix, stickerID: settings.trackingSticker, on: survivor, message: message)
        }
        return survivor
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
        _ fix: EmbedContent.Message, stickerID: UInt64?, on target: UInt64, message: GatewayMessage
    ) async {
        guard message.canTarget(target) else { return }
        guard message.canSendReplies, message.permissions.embedLinks else {
            diagnostic("Cannot send an embed reply to message \(target): \(message.canSendReplies ? "missing Embed Links" : "missing channel send permission").")
            return
        }
        do {
            try await effects.reply(channelID: message.channelID, messageID: target, content: fix.text)
        } catch { return }

        guard message.canTarget(target) else { return }
        if fix.suppressPreviews {
            if message.permissions.manageMessages {
                let flags = target == message.messageID ? message.flags : 0
                try? await effects.suppress(channelID: message.channelID, messageID: target, flags: flags)
            } else {
                diagnostic("Missing Manage Messages to suppress previews on message \(target).")
            }
        }
        await sendSticker(for: fix, stickerID: stickerID, on: target, message: message)
    }

    private func sendSticker(
        for fix: EmbedContent.Message, stickerID: UInt64?, on target: UInt64, message: GatewayMessage
    ) async {
        guard fix.hasTrackingJunk, let stickerID else { return }
        guard message.canTarget(target) else { return }
        guard message.canSendReplies else {
            diagnostic("Missing permission to send a tracking sticker to message \(target).")
            return
        }
        try? await effects.sticker(channelID: message.channelID, messageID: target, stickerID: stickerID)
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
