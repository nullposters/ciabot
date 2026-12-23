import CIABotCore
import DiscordBM
import Foundation

enum SyncUpload {
    struct Rejected: Error {}

    private static let contentPrefix = "CIABot sync "
    private static let nonceCharacters = Set("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_".utf8)

    static func makeNonce() -> String {
        withUnsafeBytes(of: UUID().uuid) { Data($0) }
            .base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }

    static func nonce(in content: String) -> String? {
        guard content.hasPrefix(contentPrefix) else { return nil }
        let nonce = content.dropFirst(contentPrefix.count)
        guard nonce.utf8.count == 22, nonce.utf8.allSatisfy(nonceCharacters.contains) else { return nil }
        return String(nonce)
    }

    static func post(_ data: Data, client: any DiscordClient, channel: UInt64, bot: UInt64, nonce: String,
                     session: GatewayConnection.IsCurrent?) async throws -> UInt64 {
        guard data.count <= ActivityDataFile.maxBytes else { throw TransferError("The sync attachment exceeds 8 MiB.") }
        let content = contentPrefix + nonce
        // Message text remains available in REST history after Discord's nonce deduplication window.
        let file = RawFile(data: .init(bytes: data), filename: "sync.json")
        let payload = Payloads.CreateMessage(content: content, nonce: .string(nonce),
                                             allowed_mentions: .init(parse: [], replied_user: false),
                                             files: [file], attachments: [.init(index: 0, filename: "sync.json")],
                                             enforce_nonce: true)
        try Task.checkCancellation()
        guard session?() != false else { throw CancellationError() }
        let reply = try await client.createMessage(channelId: ChannelSnowflake(channel), payload: payload)
        if (400..<500).contains(reply.httpResponse.status.code), reply.httpResponse.status.code != 408 {
            throw Rejected()
        }
        let response = try reply.decode()
        guard response.channel_id == ChannelSnowflake(channel), response.author?.id == UserSnowflake(bot),
              response.content == content, let id = UInt64(response.id.rawValue), id > 0 else {
            throw TransferError("Invalid sync message receipt.")
        }
        return id
    }
}
