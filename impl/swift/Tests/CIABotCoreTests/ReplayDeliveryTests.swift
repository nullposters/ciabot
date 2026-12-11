import CIABotCore
import Testing

@Test("Replay identity selects the first available author name and avatar independently")
private func replayAttribution() {
    let member = ReplayAuthor(username: "username", nickname: "nickname", displayName: "display",
                              serverAvatarURL: "server", userAvatarURL: "user", defaultAvatarURL: "default")
    #expect(member.name == "nickname" && member.avatarURL == "server")
    let user = ReplayAuthor(username: "username", nickname: "", displayName: "display",
                            serverAvatarURL: "", userAvatarURL: "user", defaultAvatarURL: "default")
    #expect(user.name == "display" && user.avatarURL == "user")
    let bare = ReplayAuthor(username: "username", defaultAvatarURL: "default")
    #expect(bare.name == "username" && bare.avatarURL == "default")
    let mixed = ReplayAuthor(username: "username", displayName: "", serverAvatarURL: "server", defaultAvatarURL: "default")
    #expect(mixed.name == "username" && mixed.avatarURL == "server")
}

@Test("Webhook display names are limited to 80 Unicode code points")
private func replayNameLength() {
    let first80 = String(repeating: "e\u{301}", count: 40)
    let author = ReplayAuthor(username: "username", nickname: first80 + "x", defaultAvatarURL: "default")
    #expect(Array(author.name.unicodeScalars) == Array(first80.unicodeScalars))
}
