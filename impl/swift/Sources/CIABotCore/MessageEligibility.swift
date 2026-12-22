import Foundation

/// Channel permissions after applying the bot's roles and channel overwrites.
/// Threads inherit these bits from their parent, including their independent send permission.
package struct MessagePermissions: Equatable, Sendable {
    package var viewChannel: Bool
    package var manageMessages: Bool
    package var manageWebhooks: Bool
    package var sendMessages: Bool
    package var sendMessagesInThreads: Bool
    package var embedLinks: Bool
    package var addReactions: Bool
    package var attachFiles: Bool

    package init(
        viewChannel: Bool = false, manageMessages: Bool = false, manageWebhooks: Bool = false,
        sendMessages: Bool = false, sendMessagesInThreads: Bool = false,
        embedLinks: Bool = false, addReactions: Bool = false, attachFiles: Bool = false
    ) {
        self.viewChannel = viewChannel
        self.manageMessages = manageMessages
        self.manageWebhooks = manageWebhooks
        self.sendMessages = sendMessages
        self.sendMessagesInThreads = sendMessagesInThreads
        self.embedLinks = embedLinks
        self.addReactions = addReactions
        self.attachFiles = attachFiles
    }
}

/// A guild member's original message, after excluding edits, bots, webhooks, forwards and system events.
package struct GatewayMessage: Sendable {
    package let guildID: UInt64
    package let channelID: UInt64
    package let messageID: UInt64
    package let authorID: UInt64
    package let authorRoles: Set<UInt64>?
    package let channelKnown: Bool
    package let boostTier: Int
    package let videoDelivery: VideoDelivery
    package let content: String
    package let timestamp: Date
    package let editedAt: Date?
    package let isReply: Bool
    package let flags: UInt64
    /// Whether the original create still describes its source. A confirmed replay has its own identity.
    package let isCurrent: @Sendable () -> Bool
    /// Whether the gateway can still account for a posted replay in the source channel.
    package let replayIsPresent: @Sendable (UInt64) -> Bool
    package let watchReplay: @Sendable (UInt64, String, ReplayAuthor) -> Void
    /// Only threads have a parent here. Category IDs never affect channel-list or webhook selection.
    package let parentID: UInt64?
    package let permissions: MessagePermissions
    /// Deleting this message would preserve its contents and any forum or media opening post.
    package let canReplace: Bool
    package let reply: ReplayText.Reply?
    package let username: String
    package let nickname: String?
    package let displayName: String?
    package let serverAvatarURL: String?
    package let userAvatarURL: String?
    package let defaultAvatarURL: String

    package init(
        guildID: UInt64, channelID: UInt64, messageID: UInt64, authorID: UInt64, content: String,
        authorRoles: Set<UInt64>? = [], channelKnown: Bool = true, boostTier: Int = 0, videoDelivery: VideoDelivery = .inline,
        timestamp: Date = Date(), editedAt: Date? = nil, isReply: Bool = false, flags: UInt64 = 0, parentID: UInt64? = nil,
        permissions: MessagePermissions = .init(), canReplace: Bool = true, reply: ReplayText.Reply? = nil,
        username: String = "", nickname: String? = nil, displayName: String? = nil,
        serverAvatarURL: String? = nil, userAvatarURL: String? = nil, defaultAvatarURL: String = "",
        watchReplay: @escaping @Sendable (UInt64, String, ReplayAuthor) -> Void = { _, _, _ in },
        replayIsPresent: @escaping @Sendable (UInt64) -> Bool = { _ in true }, isCurrent: @escaping @Sendable () -> Bool = { true }
    ) {
        self.guildID = guildID
        self.channelID = channelID
        self.messageID = messageID
        self.authorID = authorID
        self.authorRoles = authorRoles
        self.channelKnown = channelKnown
        self.boostTier = boostTier
        self.videoDelivery = videoDelivery
        self.content = content
        self.timestamp = timestamp
        self.editedAt = editedAt
        self.isReply = isReply
        self.flags = flags
        self.isCurrent = isCurrent
        self.replayIsPresent = replayIsPresent
        self.watchReplay = watchReplay
        self.parentID = parentID
        self.permissions = permissions
        self.canReplace = canReplace
        self.reply = reply
        self.username = username
        self.nickname = nickname
        self.displayName = displayName
        self.serverAvatarURL = serverAvatarURL
        self.userAvatarURL = userAvatarURL
        self.defaultAvatarURL = defaultAvatarURL
    }
}

package struct MessageEligibility: Sendable {
    package let canRedact: Bool
    package let canTally: Bool
    package let canFixEmbeds: Bool
    package let canReact: Bool
    package private(set) var canRecord: Bool
    private(set) var originalConsent: DossierEnlistment?

    package mutating func constrainRecording(to intake: DossierIntake?, for message: GatewayMessage) {
        guard canRecord, let intake,
              Self.allowsDossierChannel(message, channels: intake.dossierChannels),
              Self.allowsChannel(message.channelID, parent: message.parentID, known: message.channelKnown,
                                 mode: intake.channelMode, channels: intake.channels) else {
            canRecord = false
            return
        }
        originalConsent = intake.enlistment
    }

    package static func bypasses(_ content: String, prefix: String) -> Bool {
        !prefix.isEmpty && content.utf8.starts(with: prefix.utf8)
    }

    package static func allowsChannel(
        _ channel: UInt64, parent: UInt64?, known: Bool, settings: GuildSettings
    ) -> Bool {
        allowsChannel(channel, parent: parent, known: known, mode: settings.channelMode, channels: settings.channels)
    }

    private static func allowsChannel(_ channel: UInt64, parent: UInt64?, known: Bool, mode: ChannelMode, channels: [UInt64]) -> Bool {
        let listed = channels.contains(channel) || parent.map(channels.contains) == true
        switch mode {
        case .all: return true
        case .allow: return listed
        case .deny: return !listed && (known || channels.isEmpty)
        }
    }

    private static func allowsDossierChannel(_ message: GatewayMessage, channels: [UInt64]) -> Bool {
        channels.isEmpty || channels.contains(message.parentID ?? message.channelID)
    }

    package static func evaluate(_ message: GatewayMessage, settings: GuildSettings, now: Date) -> Self? {
        guard !bypasses(message.content, prefix: settings.bypassPrefix) else { return nil }
        let allowed = allowsChannel(message.channelID, parent: message.parentID, known: message.channelKnown, settings: settings)
        guard allowed || settings.channelsCover == .redaction else { return nil }
        var excluded = settings.excludedFeatures(author: message.authorID, roles: message.authorRoles ?? [])
        // On member lookup failure, withhold only effects whose permission could depend on roles.
        if message.authorRoles == nil {
            for entry in settings.exclusions {
                if case .role = entry.target { excluded.formUnion(entry.features) }
            }
        }
        return Self(
            canRedact: allowed && message.canReplace && settings.enabled && !settings.isPaused(at: now)
                && !excluded.contains(.redaction),
            canTally: settings.talliesEnabled && !excluded.contains(.tallies),
            canFixEmbeds: settings.embedsEnabled && !excluded.contains(.embeds),
            canReact: settings.reactionsEnabled && !excluded.contains(.reactions),
            canRecord: settings.dossiersEnabled && message.channelKnown && !excluded.contains(.dossiers)
                && allowsDossierChannel(message, channels: settings.dossierChannels)
        )
    }
}
