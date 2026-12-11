package struct ReplayAuthor: Sendable {
    package let name: String
    package let avatarURL: String

    package init(
        username: String, nickname: String? = nil, displayName: String? = nil,
        serverAvatarURL: String? = nil, userAvatarURL: String? = nil, defaultAvatarURL: String
    ) {
        let display = [nickname, displayName].compactMap { $0 }.first { !$0.isEmpty } ?? username
        name = String(display.unicodeScalars.prefix(80))
        avatarURL = [serverAvatarURL, userAvatarURL].compactMap { $0 }.first { !$0.isEmpty } ?? defaultAvatarURL
    }
}

package struct ReplaySource: Sendable {
    package let channelID: UInt64
    package let parentChannelID: UInt64?
    package let messageID: UInt64
    package let manageMessages: Bool
    package let manageWebhooks: Bool
    package let author: ReplayAuthor
    package let isCurrent: @Sendable () -> Bool

    package init(
        channelID: UInt64, parentChannelID: UInt64? = nil, messageID: UInt64,
        manageMessages: Bool, manageWebhooks: Bool, author: ReplayAuthor,
        isCurrent: @escaping @Sendable () -> Bool = { true }
    ) {
        self.channelID = channelID
        self.parentChannelID = parentChannelID
        self.messageID = messageID
        self.manageMessages = manageMessages
        self.manageWebhooks = manageWebhooks
        self.author = author
        self.isCurrent = isCurrent
    }

    package var webhookChannelID: UInt64 { parentChannelID ?? channelID }
    package var threadID: UInt64? { parentChannelID == nil ? nil : channelID }
}

package enum ReplayFailure: Sendable, Equatable {
    case missingPermissions
    case tooLong
    case postFailed
    case rolledBack
}

package enum ReplayOutcome: Sendable, Equatable {
    case original(messageID: UInt64, reason: ReplayFailure)
    case replaced(messageID: UInt64)
    /// The author edited or deleted the message before replacement completed.
    case sourceChanged(originalID: UInt64)
    case cleanupFailed(originalID: UInt64, replayID: UInt64)
    /// Discord may have accepted the post, but its message or destination is unconfirmed.
    case unconfirmedPost(originalID: UInt64)
    /// Deleting the replay could remove the only surviving copy.
    case unconfirmedDelete(originalID: UInt64, replayID: UInt64)
}
