import CIABotCore
import DiscordBM
import Foundation

struct DiscordMessageEffects: Sendable {
    enum DeliveryError: Error { case failed }

    private let client: any DiscordClient
    private let diagnostic: @Sendable (String) -> Void

    init(
        client: any DiscordClient,
        diagnostic: @escaping @Sendable (String) -> Void = { FileHandle.standardError.write(Data(($0 + "\n").utf8)) }
    ) {
        self.client = client
        self.diagnostic = diagnostic
    }

    func reply(channelID: UInt64, messageID: UInt64, content: String) async throws {
        try await sendReply("Send fixed links", channelID: channelID, messageID: messageID, content: content)
    }

    func sticker(channelID: UInt64, messageID: UInt64, stickerID: UInt64) async throws {
        try await sendReply("Send tracking sticker", channelID: channelID, messageID: messageID, stickerID: stickerID)
    }

    func upload(channelID: UInt64, messageID: UInt64, video: Video) async throws {
        let file = RawFile(data: .init(bytes: video.bytes), filename: "video.mp4")
        try await sendReply("Upload video", channelID: channelID, messageID: messageID, file: file)
    }

    private func sendReply(
        _ operation: String, channelID: UInt64, messageID: UInt64, content: String? = nil, stickerID: UInt64? = nil,
        file: RawFile? = nil
    ) async throws {
        let channel = ChannelSnowflake(String(channelID))
        let payload = Payloads.CreateMessage(
            content: content, allowed_mentions: .init(parse: [], replied_user: false),
            message_reference: .init(message_id: .init(String(messageID)), channel_id: channel, fail_if_not_exists: true),
            sticker_ids: stickerID.map { [String($0)] }, files: file.map { [$0] }
        )
        try await perform(operation, channelID: channelID, messageID: messageID) {
            try await client.createMessage(channelId: channel, payload: payload).guardSuccess()
        }
    }

    func suppress(channelID: UInt64, messageID: UInt64, flags: UInt64) async throws {
        let endpoint = APIEndpoint.updateMessage(channelId: .init(String(channelID)), messageId: .init(String(messageID)))
        try await perform("Suppress previews", channelID: channelID, messageID: messageID) {
            let result: DiscordHTTPResponse = try await client.send(
                request: .init(to: endpoint), payload: Suppression(existingFlags: flags)
            )
            try result.guardSuccess()
        }
    }

    /// Each entry of ReactionValue.reactions is either one Unicode reaction or a Discord custom emoji mention.
    func react(channelID: UInt64, messageID: UInt64, emoji: String) async throws {
        let name: String
        if emoji.hasPrefix("<"), let colon = emoji.firstIndex(of: ":") {
            // Both <:name:id> and <a:name:id> use name:id in the reaction route.
            name = String(emoji[emoji.index(after: colon)...].dropLast())
        } else {
            name = emoji
        }
        // Discord decides whether to accept a Unicode reaction. DiscordBM's Reaction.unicodeEmoji
        // would reject spec-valid values before sending. The endpoint still URL-encodes the path.
        let endpoint = APIEndpoint.addMessageReaction(
            channelId: .init(String(channelID)), messageId: .init(String(messageID)), emojiName: name
        )
        try await perform("Add reaction", channelID: channelID, messageID: messageID) {
            let result: DiscordHTTPResponse = try await client.send(request: .init(to: endpoint))
            try result.guardSuccess()
        }
    }

    private func perform(
        _ operation: String, channelID: UInt64, messageID: UInt64, send: () async throws -> Void
    ) async throws {
        do {
            try await send()
        } catch {
            let status: String
            if case DiscordHTTPError.badStatusCode(let response) = error {
                status = " (HTTP \(response.status.code))"
            } else {
                status = ""
            }
            diagnostic("\(operation) failed for message \(messageID) in channel \(channelID)\(status).")
            throw DeliveryError.failed
        }
    }
}

/// DiscordBM's EditMessage validates every flag as a newly set flag. Discord's flags edit
/// needs the existing bits as well, including flags such as HAS_THREAD.
private struct Suppression: Encodable, ValidatablePayload {
    let flags: IntBitField<DiscordChannel.Message.Flag>

    init(existingFlags: UInt64) {
        var flags = IntBitField<DiscordChannel.Message.Flag>(rawValue: existingFlags)
        flags.insert(.suppressEmbeds)
        self.flags = flags
    }

    func validate() -> [ValidationFailure] { return [] }
}
