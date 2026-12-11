import CIABotCore
import DiscordBM

actor DiscordReplay {
    private enum CachedWebhook {
        case resolving(Task<WebhookAddress, any Error>)
        case ready(WebhookAddress)
        case stale(WebhookSnowflake)
    }

    private enum SetupFailure: Error { case missingAddress }
    private struct PostedMessage: Decodable { let id: MessageSnowflake }

    private let client: any DiscordClient
    private let botUserID: UserSnowflake
    private let log: @Sendable (String) -> Void
    private var webhooks: [UInt64: CachedWebhook] = [:]

    init(client: any DiscordClient, botUserID: UInt64, log: @escaping @Sendable (String) -> Void) {
        self.client = client
        self.botUserID = UserSnowflake(botUserID)
        self.log = log
    }

    func deliver(_ source: ReplaySource, body: String) async -> ReplayOutcome {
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
                return .original(messageID: source.messageID, reason: .postFailed)
            }
            let response: DiscordHTTPResponse
            do {
                response = try await client.executeWebhookWithResponse(
                    address: address, threadId: source.threadID.map { ChannelSnowflake($0) }, payload: payload
                ).httpResponse
            } catch DiscordHTTPError.rateLimited {
                log("Webhook post for message \(source.messageID) was rate limited before sending.")
                return .original(messageID: source.messageID, reason: .postFailed)
            } catch is ValidationError, is EncodingError {
                log("Webhook payload for message \(source.messageID) could not be sent.")
                return .original(messageID: source.messageID, reason: .postFailed)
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
                    // A delayed response from the old hook must not evict another message's new one.
                    if case let .ready(current) = webhooks[channel], current == address {
                        webhooks[channel] = .stale(address.id)
                    }
                    if !retriedStaleHook {
                        retriedStaleHook = true
                        continue
                    }
                }
                log("Webhook post for message \(source.messageID) failed (HTTP \(response.status.code)).")
                return .original(messageID: source.messageID, reason: .postFailed)
            }

            guard let posted = try? response.decode(as: PostedMessage.self),
                  let id = UInt64(posted.id.rawValue), id != 0, id != source.messageID else {
                log("Webhook post for message \(source.messageID) returned no usable replay ID.")
                return .unconfirmedPost(originalID: source.messageID)
            }
            // Once the post is confirmed, finish the delete/rollback even if the gateway task is cancelled.
            return await Task { await finish(source: source, address: address, replayID: id) }.value
        }
    }

    private func finish(source: ReplaySource, address: WebhookAddress, replayID: UInt64) async -> ReplayOutcome {
        let originalID = source.messageID
        do {
            let deleted = try await client.deleteMessage(channelId: .init(source.channelID), messageId: .init(originalID))
            guard deleted.status.code < 500 else {
                log("Could not confirm deletion of original \(originalID) (HTTP \(deleted.status.code)). Preserving replay \(replayID).")
                return .unconfirmedDelete(originalID: originalID, replayID: replayID)
            }
            if Self.removed(deleted) { return .replaced(messageID: replayID) }
            log("Delete original \(originalID) failed (HTTP \(deleted.status.code)). Removing replay \(replayID).")
        } catch DiscordHTTPError.rateLimited {
            log("Delete original \(originalID) was rate limited before sending. Removing replay \(replayID).")
        } catch {
            log("Could not confirm deletion of original \(originalID). Preserving replay \(replayID).")
            return .unconfirmedDelete(originalID: originalID, replayID: replayID)
        }
        do {
            let rollback = try await client.deleteWebhookMessage(
                address: address, messageId: .init(replayID), threadId: source.threadID.map { ChannelSnowflake($0) }
            )
            if Self.removed(rollback) { return .original(messageID: originalID, reason: .rolledBack) }
        } catch { /* Report the operation and IDs without formatting the transport error. */ }
        log("Could not remove replay \(replayID) after failing to delete original \(originalID).")
        return .cleanupFailed(originalID: originalID, replayID: replayID)
    }

    private static func removed(_ response: DiscordHTTPResponse) -> Bool {
        guard let error = response.asError() else { return true }
        if case let .jsonError(detail) = error { return detail.code == .unknownMessage }
        return false
    }

    private func webhook(in channelID: UInt64) async throws -> WebhookAddress {
        let stale: WebhookSnowflake?
        switch webhooks[channelID] {
        case let .ready(address): return address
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
        for hook in existing where hook.type == .incoming && hook.name == "CIABot" && hook.user?.id == botUserID &&
            hook.id != stale && (hook.channel_id == nil || hook.channel_id == channel) {
            if let address = Self.address(of: hook) { return address }
        }
        do {
            let created = try await client.createWebhook(channelId: channel, payload: .init(name: "CIABot")).decode()
            guard let address = Self.address(of: created) else { throw SetupFailure.missingAddress }
            return address
        } catch {
            log("Create replay webhook failed for channel \(channelID).")
            throw error
        }
    }

    private static func address(of hook: Webhook) -> WebhookAddress? {
        guard let id = UInt64(hook.id.rawValue), id != 0, let token = hook.token, !token.isEmpty else { return nil }
        return .deconstructed(id: hook.id, token: token)
    }
}
