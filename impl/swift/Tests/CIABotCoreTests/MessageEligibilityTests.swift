import CIABotCore
import Foundation
import Testing

private let now = Date(timeIntervalSince1970: 1_000)
private func message(_ content: String = "word", parent: UInt64? = nil, canReplace: Bool = true) -> GatewayMessage {
    .init(guildID: 1, channelID: 2, messageID: 3, authorID: 4, content: content,
          parentID: parent, canReplace: canReplace)
}

@Test("Bypass prefixes match the original scalar sequence and exclude all effects")
private func bypasses() {
    var settings = GuildSettings.defaults
    #expect(MessageEligibility.evaluate(message(">> word"), settings: settings, now: now) == nil)
    #expect(MessageEligibility.evaluate(message(" >>word"), settings: settings, now: now) != nil)
    settings.bypassPrefix = "é"
    #expect(MessageEligibility.evaluate(message("é\u{301}"), settings: settings, now: now) == nil)
    #expect(MessageEligibility.evaluate(message("e\u{301}"), settings: settings, now: now) != nil)
    settings.bypassPrefix = ""
    #expect(MessageEligibility.evaluate(message(""), settings: settings, now: now)?.canRedact == true)
}

@Test("Disabled redaction, pauses and content gates preserve eligibility for other effects")
private func redactionGates() {
    var settings = GuildSettings.defaults
    settings.enabled = false
    #expect(MessageEligibility.evaluate(message(), settings: settings, now: now)?.canRedact == false)
    settings.enabled = true
    settings.pausedForever = true
    #expect(MessageEligibility.evaluate(message(), settings: settings, now: now)?.canRedact == false)
    settings.pausedForever = false
    settings.pausedUntil = now.addingTimeInterval(1)
    #expect(MessageEligibility.evaluate(message(), settings: settings, now: now)?.canRedact == false)
    settings.pausedUntil = now
    #expect(MessageEligibility.evaluate(message(), settings: settings, now: now)?.canRedact == true)
    #expect(MessageEligibility.evaluate(message(canReplace: false), settings: settings, now: now)?.canRedact == false)
}

@Test("Allow and deny lists include either the thread or its parent and all ignores the list")
private func channelModes() {
    var settings = GuildSettings.defaults
    for listedID: UInt64 in [2, 8, 99] {
        settings.channels = [listedID]
        for mode: ChannelMode in [.all, .allow, .deny] {
            settings.channelMode = mode
            let listed = listedID == 2 || listedID == 8
            #expect(MessageEligibility.evaluate(message(parent: 8), settings: settings, now: now)?.canRedact
                == (mode == .all || (mode == .allow ? listed : !listed)))
        }
    }
}
