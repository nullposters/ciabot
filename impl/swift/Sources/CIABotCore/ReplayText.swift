package enum ReplayText {
    package static let maxLength = 2000

    package struct Reply: Sendable {
        package enum Author: Sendable {
            case user(id: String)
            case unknown
            case webhook
        }

        let guildID: String
        let channelID: String
        let messageID: String
        let author: Author

        package init(guildID: String, channelID: String, messageID: String, author: Author = .unknown) {
            self.guildID = guildID
            self.channelID = channelID
            self.messageID = messageID
            self.author = author
        }
    }

    package enum Result: Equatable, Sendable {
        case body(String)
        case overLimit
    }

    /// Formats the edited text and counts the reply quote and line feed toward the code-point limit.
    package static func format(_ editedText: String, replyingTo reply: Reply? = nil) -> Result {
        let body: String
        if let reply {
            let link = "https://discord.com/channels/\(reply.guildID)/\(reply.channelID)/\(reply.messageID)"
            let mention: String
            switch reply.author {
            case let .user(id):
                mention = "<@\(id)>: "
            case .unknown, .webhook:
                mention = ""
            }
            body = "> ↪ Replying to \(mention)\(link)\n\(editedText)"
        } else {
            body = editedText
        }

        guard body.unicodeScalars.count <= maxLength else { return .overLimit }
        return .body(body)
    }
}
