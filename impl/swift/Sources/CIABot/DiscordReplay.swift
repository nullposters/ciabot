import CIABotCore
import DiscordBM

actor DiscordReplay {
    private enum CachedWebhook {
        case resolving(Task<WebhookAddress, any Error>)
        case ready(WebhookAddress)
        case stale(WebhookSnowflake)
    }

    private enum SetupFailure: Error { case missingAddress }
    private struct PostedMessage: Decodable {
        let id: MessageSnowflake
        let channel_id: ChannelSnowflake?
        let webhook_id: WebhookSnowflake?
        let author: DiscordUser?
    }

    private let client: any DiscordClient
    private let writeClient: any DiscordClient
    private let botUserID: UserSnowflake
    private let log: @Sendable (String) -> Void
    private var webhooks: [UInt64: CachedWebhook] = [:]

    init(client: any DiscordClient, botUserID: UInt64, writeClient: (any DiscordClient)? = nil,
         log: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.writeClient = writeClient ?? client
        self.botUserID = UserSnowflake(botUserID)
        self.log = log
    }

    func deliver(_ source: ReplaySource, body: String) async -> ReplayOutcome {
        guard source.isCurrent() else { return .sourceChanged(originalID: source.messageID) }
        let channel = source.webhookChannelID
        guard source.manageMessages && source.manageWebhooks else {
            if !source.manageMessages { log("Replay in channel \(channel) requires Manage Messages.") }
            if !source.manageWebhooks { log("Replay in channel \(channel) requires Manage Webhooks.") }
            return .original(messageID: source.messageID, reason: .missingPermissions)
        }
        guard body.unicodeScalars.count <= ReplayText.maxLength else {
            log("Replay of message \(source.messageID) exceeds the message length limit.")
            return .original(messageID: source.messageID, reason: .tooLong)
        }

        let payload = Payloads.ExecuteWebhook(content: body, username: source.author.name, avatar_url: source.author.avatarURL,
                                             allowed_mentions: .init(parse: [], replied_user: false))
        var retriedStaleHook = false
        while true {
            let address: WebhookAddress
            do {
                address = try await webhook(in: channel)
            } catch {
                // Discord errors can contain the token in the request path or response body.
                return Self.postFailed(source)
            }
            let response: DiscordHTTPResponse
            guard source.isCurrent() else { return .sourceChanged(originalID: source.messageID) }
            do {
                response = try await writeClient.executeWebhookWithResponse(
                    address: address, threadId: source.threadID.map { ChannelSnowflake($0) }, payload: payload
                ).httpResponse
            } catch DiscordHTTPError.rateLimited {
                log("Webhook post for message \(source.messageID) was rate limited before sending.")
                return Self.postFailed(source)
            } catch is ValidationError, is EncodingError {
                log("Webhook payload for message \(source.messageID) could not be sent.")
                return Self.postFailed(source)
            } catch {
                log("Could not confirm the webhook post for message \(source.messageID).")
                return .unconfirmedPost(originalID: source.messageID)
            }

            guard response.status.code < 500 else {
                log("Could not confirm the webhook post for message \(source.messageID) (HTTP \(response.status.code)).")
                return .unconfirmedPost(originalID: source.messageID)
            }
            if let error = response.asError() {
                if case let .jsonError(detail) = error, detail.code == .unknownWebhook || detail.code == .invalidWebhookToken {
                    invalidate(address, in: channel)
                    guard source.isCurrent() else { return .sourceChanged(originalID: source.messageID) }
                    if !retriedStaleHook {
                        retriedStaleHook = true
                        continue
                    }
                }
                log("Webhook post for message \(source.messageID) failed (HTTP \(response.status.code)).")
                return Self.postFailed(source)
            }

            guard let posted = try? response.decode(as: PostedMessage.self),
                  let id = UInt64(posted.id.rawValue), id != 0, id != source.messageID else {
                log("Webhook post for message \(source.messageID) returned no usable replay ID.")
                return .unconfirmedPost(originalID: source.messageID)
            }
            guard posted.webhook_id == address.id, let actualChannel = posted.channel_id,
                  let actualID = UInt64(actualChannel.rawValue), actualID != 0 else {
                invalidate(address, in: channel)
                log("Could not confirm the destination of replay \(id) for original \(source.messageID).")
                return .unconfirmedPost(originalID: source.messageID)
            }
            // A webhook can move between the preflight and the post. Never remove the original across channels.
            if actualID != source.channelID {
                invalidate(address, in: channel)
                log("Replay \(id) for original \(source.messageID) landed in unexpected channel \(actualID). Removing replay.")
                return await Task {
                    if await removeMisplaced(posted.id, in: actualChannel, using: address) {
                        return Self.afterRollback(source, originalGone: false)
                    }
                    log("Could not confirm removal of misplaced replay \(id) for original \(source.messageID).")
                    return .cleanupFailed(originalID: source.messageID, replayID: id)
                }.value
            }
            // Once the destination is confirmed, finish the delete/rollback even if the gateway task is cancelled.
            return await Task {
                await finish(source: source, body: body, address: address, replayID: id, nativeAuthor: posted.author)
            }.value
        }
    }

    private func removeMisplaced(_ id: MessageSnowflake, in channel: ChannelSnowflake, using address: WebhookAddress) async -> Bool {
        if let deletion = try? await client.deleteMessage(channelId: channel, messageId: id), Self.removed(deletion) {
            return true
        }
        // The bot may lack access to the destination, but the posting webhook can remove its own
        // message. The post identifies the channel without saying whether it is a thread.
        for threadID in [nil, channel] {
            let deletion = try? await client.deleteWebhookMessage(address: address, messageId: id, threadId: threadID)
            // Unknown Message on an inferred route could refer to the wrong channel.
            if let deletion, deletion.asError() == nil { return true }
        }
        return false
    }

    private static func postFailed(_ source: ReplaySource) -> ReplayOutcome {
        source.isCurrent() ? .original(messageID: source.messageID, reason: .postFailed) : .sourceChanged(originalID: source.messageID)
    }

    private static func afterRollback(_ source: ReplaySource, originalGone: Bool) -> ReplayOutcome {
        if originalGone || !source.isCurrent() { return .sourceChanged(originalID: source.messageID) }
        return .original(messageID: source.messageID, reason: .rolledBack)
    }

    private func finish(source: ReplaySource, body: String, address: WebhookAddress, replayID: UInt64,
                        nativeAuthor: DiscordUser?) async -> ReplayOutcome {
        let originalID = source.messageID
        let channel = ChannelSnowflake(source.channelID)
        let replay = MessageSnowflake(replayID)
        // A gateway gap can hide an edit that keeps identical content or adds media. Both
        // reads use the uncached bot-authenticated channel endpoint, independent of the webhook.
        // Even if the replay disappeared during POST, verify the original before
        // deciding whether it can receive fallback replies and reactions.
        guard source.isCurrent(),
              let original = try? await writeClient.getMessage(channelId: channel, messageId: .init(originalID)).decode(),
              original.id == .init(originalID), original.channel_id == channel,
              original.author?.id == .init(source.originalAuthorID), original.author?.bot != true, original.webhook_id == nil,
              original.content.utf8.elementsEqual(source.originalContent.utf8), original.edited_timestamp?.date == source.originalEditedAt,
              original.type == (source.isReply ? .reply : .default), original.message_reference?.type != .forward,
              original.flags?.contains(.hasSnapshot) != true, original.message_snapshots?.isEmpty != false,
              original.attachments.isEmpty, original.sticker_items?.isEmpty != false, original.stickers?.isEmpty != false,
              original.poll == nil else {
            log("Could not verify original \(originalID) before deletion. Removing replay \(replayID).")
            return await rollback(source, address: address, replayID: replayID, originalGone: true)
        }
        source.watchReplay(replayID, body)
        guard source.isCurrent(), source.replayIsPresent(replayID),
              let copy = try? await writeClient.getMessage(channelId: channel, messageId: replay).decode(),
              copy.id == replay, copy.channel_id == channel, copy.webhook_id == address.id, copy.content.utf8.elementsEqual(body.utf8),
              Self.hasAttribution(copy, source: source, nativeAuthor: nativeAuthor),
              source.isCurrent(), source.replayIsPresent(replayID) else {
            log("Could not verify replay \(replayID) before deleting original \(originalID). Removing replay.")
            return await rollback(source, address: address, replayID: replayID, originalGone: false)
        }
        var originalGone = false
        do {
            let deleted = try await writeClient.deleteMessage(channelId: .init(source.channelID), messageId: .init(originalID))
            guard deleted.status.code < 500 else {
                log("Could not confirm deletion of original \(originalID) (HTTP \(deleted.status.code)). Preserving replay \(replayID).")
                return .unconfirmedDelete(originalID: originalID, replayID: replayID)
            }
            guard let error = deleted.asError() else { return .replaced(messageID: replayID) }
            // An unknown original was already deleted by someone else. Do not resurrect it.
            if case let .jsonError(detail) = error { originalGone = detail.code == .unknownMessage }
            log("Delete original \(originalID) failed (HTTP \(deleted.status.code)). Removing replay \(replayID).")
        } catch DiscordHTTPError.rateLimited {
            log("Delete original \(originalID) was rate limited before sending. Removing replay \(replayID).")
        } catch {
            log("Could not confirm deletion of original \(originalID). Preserving replay \(replayID).")
            return .unconfirmedDelete(originalID: originalID, replayID: replayID)
        }
        return await rollback(source, address: address, replayID: replayID, originalGone: originalGone)
    }

    private static func hasAttribution(_ message: DiscordChannel.Message, source: ReplaySource, nativeAuthor: DiscordUser?) -> Bool {
        guard let nativeAuthor, let avatar = nativeAuthor.avatar, !avatar.isEmpty else { return false }
        return nativeAuthor.username.utf8.elementsEqual(source.author.name.utf8) &&
            message.author?.username.utf8.elementsEqual(source.author.name.utf8) == true && message.author?.avatar == avatar
    }

    private func rollback(_ source: ReplaySource, address: WebhookAddress, replayID: UInt64, originalGone: Bool) async -> ReplayOutcome {
        // A moved webhook can report Unknown Message even when the copy is still in its old channel.
        let channelDelete = try? await client.deleteMessage(channelId: .init(source.channelID), messageId: .init(replayID))
        if let channelDelete, Self.removed(channelDelete) { return Self.afterRollback(source, originalGone: originalGone) }
        let fallback = try? await client.deleteWebhookMessage(
            address: address, messageId: .init(replayID), threadId: source.threadID.map { ChannelSnowflake($0) }
        )
        guard let fallback, fallback.asError() == nil else {
            log("Could not confirm removal of replay \(replayID) for original \(source.messageID).")
            return .cleanupFailed(originalID: source.messageID, replayID: replayID)
        }
        return Self.afterRollback(source, originalGone: originalGone)
    }

    private static func removed(_ response: DiscordHTTPResponse) -> Bool {
        guard let error = response.asError() else { return true }
        if case let .jsonError(detail) = error { return detail.code == .unknownMessage }
        return false
    }

    private func invalidate(_ address: WebhookAddress, in channelID: UInt64) {
        // A delayed response from an old hook must not evict another message's new one.
        if case let .ready(current) = webhooks[channelID], current == address {
            webhooks[channelID] = .stale(address.id)
        }
    }

    private func webhook(in channelID: UInt64) async throws -> WebhookAddress {
        let stale: WebhookSnowflake?
        switch webhooks[channelID] {
        case let .ready(address):
            // A cached token still works after a moderator moves its webhook. Check with bot
            // authentication before putting any message content on that credential.
            let matches: Bool
            do {
                let response = try await client.getWebhook(id: address.id)
                if [403, 404].contains(response.httpResponse.status.code) {
                    matches = false
                } else {
                    let hook = try response.decode()
                    matches = hook.id == address.id && isOwnWebhook(hook, in: ChannelSnowflake(channelID))
                }
            } catch {
                log("Check cached replay webhook failed for channel \(channelID).")
                throw error
            }
            if case let .ready(current) = webhooks[channelID], current == address {
                if matches { return address }
                // Let a fresh, channel-scoped list establish ownership again before creating anything.
                webhooks[channelID] = nil
            }
            return try await webhook(in: channelID)
        case let .resolving(task): return try await task.value
        case let .stale(id): stale = id
        case nil: stale = nil
        }
        // All threads of a parent share this lookup. Only its task publishes or clears its result.
        let task = Task {
            do {
                let address = try await resolve(in: channelID, excluding: stale)
                webhooks[channelID] = .ready(address)
                return address
            } catch {
                webhooks[channelID] = stale.map(CachedWebhook.stale)
                throw error
            }
        }
        webhooks[channelID] = .resolving(task)
        return try await task.value
    }

    private func resolve(in channelID: UInt64, excluding stale: WebhookSnowflake?) async throws -> WebhookAddress {
        let channel = ChannelSnowflake(channelID)
        let existing: [Webhook]
        do {
            existing = try await client.listChannelWebhooks(channelId: channel).decode()
        } catch {
            log("List replay webhooks failed for channel \(channelID).")
            throw error
        }
        for hook in existing where hook.id != stale && isOwnWebhook(hook, in: channel) {
            if let address = Self.address(of: hook) { return address }
        }
        do {
            let created = try await client.createWebhook(channelId: channel, payload: .init(name: "CIABot")).decode()
            guard created.channel_id == channel, let address = Self.address(of: created) else { throw SetupFailure.missingAddress }
            return address
        } catch {
            log("Create replay webhook failed for channel \(channelID).")
            throw error
        }
    }

    private func isOwnWebhook(_ hook: Webhook, in channel: ChannelSnowflake) -> Bool {
        hook.type == .incoming && hook.name == "CIABot" && hook.user?.id == botUserID && hook.channel_id == channel
    }

    private static func address(of hook: Webhook) -> WebhookAddress? {
        guard let id = UInt64(hook.id.rawValue), id != 0, let token = hook.token, !token.isEmpty else { return nil }
        return .deconstructed(id: hook.id, token: token)
    }
}
