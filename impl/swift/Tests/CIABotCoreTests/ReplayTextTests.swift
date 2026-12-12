import Testing

@testable import CIABotCore

private struct ReplayFixtureHeader: Decodable {
    let maxLength: Int

    enum CodingKeys: String, CodingKey {
        case maxLength = "max_length"
    }
}

private struct ReplayCase: Decodable, Sendable, CustomTestStringConvertible {
    struct Repetition: Decodable, Sendable {
        let unit: String
        let count: Int
    }

    struct Reply: Decodable, Sendable {
        let guildID: String
        let channelID: String
        let messageID: String
        let authorID: String?

        enum CodingKeys: String, CodingKey {
            case guildID = "guild_id"
            case channelID = "channel_id"
            case messageID = "message_id"
            case authorID = "author_id"
        }
    }

    let name: String
    let censored: String?
    let censoredRepeat: Repetition?
    let reply: Reply?
    let want: String?
    let wantLength: Int?
    let tooLong: Bool?

    enum CodingKeys: String, CodingKey {
        case name, censored, reply, want
        case censoredRepeat = "censored_repeat"
        case wantLength = "want_length"
        case tooLong = "too_long"
    }

    var testDescription: String { name }
}

@Test("The replay limit matches replay.json")
private func sharedReplayLimit() throws {
    let fixture = try SharedFixtures.load("replay.json", as: ReplayFixtureHeader.self)
    #expect(ReplayText.maxLength == fixture.maxLength)
}

@Test("Shared replay fixture", arguments: try SharedFixtures.cases("replay.json", as: ReplayCase.self))
private func sharedReplayCase(_ fixture: ReplayCase) throws {
    let editedText: String
    switch (fixture.censored, fixture.censoredRepeat) {
    case let (text?, nil):
        editedText = text
    case let (nil, repetition?):
        try #require(repetition.count >= 0)
        editedText = String(repeating: repetition.unit, count: repetition.count)
    default:
        Issue.record("Expected exactly one replay text input")
        return
    }

    let reply = fixture.reply.map { reply in
        ReplayText.Reply(
            guildID: reply.guildID,
            channelID: reply.channelID,
            messageID: reply.messageID,
            author: reply.authorID.map { .user(id: $0) } ?? .unknown
        )
    }
    let result = ReplayText.format(editedText, replyingTo: reply)

    switch (result, fixture.want, fixture.wantLength, fixture.tooLong) {
    case let (.body(body), expected?, nil, nil):
        #expect(body.utf8.elementsEqual(expected.utf8))
    case let (.body(body), nil, expectedLength?, nil):
        #expect(body.unicodeScalars.count == expectedLength)
    case (.overLimit, nil, nil, true?):
        break
    default:
        Issue.record("Unexpected result for the replay fixture's expected text, length or over-limit status")
    }
}

@Test("A reply to a webhook starts with a link-only quote")
private func webhookReply() {
    let reply = ReplayText.Reply(guildID: "1", channelID: "2", messageID: "3", author: .webhook)
    #expect(ReplayText.format("edited", replyingTo: reply) == .body(
        "> ↪ Replying to https://discord.com/channels/1/2/3\nedited"
    ))
}

@Test("Combining marks and the reply line count separately toward the replay limit")
private func combiningMarkBoundary() {
    let reply = ReplayText.Reply(guildID: "1", channelID: "2", messageID: "3", author: .user(id: "4"))
    let quote = "> ↪ Replying to <@4>: https://discord.com/channels/1/2/3\n"
    let editedText = String(repeating: "e\u{301}", count: 971) + "e"
    let expected = quote + editedText

    #expect(expected.unicodeScalars.count == 2000)
    guard case let .body(body) = ReplayText.format(editedText, replyingTo: reply) else {
        Issue.record("Expected a replay body at exactly 2,000 code points")
        return
    }
    #expect(body.utf8.elementsEqual(expected.utf8))
    #expect(ReplayText.format(editedText + "\u{301}", replyingTo: reply) == .overLimit)
}
