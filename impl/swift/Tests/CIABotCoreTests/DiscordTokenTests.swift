import Foundation
import Testing

@testable import CIABotCore

@Test func loadDiscordToken() throws {
    let file = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    #expect(try DiscordToken.load(environment: [:], envFile: file.path) == nil)
    try "# local settings\nexport DISCORD_TOKEN = 'file-token' # test\n"
        .write(to: file, atomically: true, encoding: .utf8)
    defer { try? FileManager.default.removeItem(at: file) }

    #expect(try DiscordToken.load(environment: [:], envFile: file.path) == "file-token")
    #expect(try DiscordToken.load(environment: ["DISCORD_TOKEN": "env-token"], envFile: file.path) == "env-token")
    try "DISCORD_TOKEN=file-token\r\n".write(to: file, atomically: true, encoding: .utf8)
    #expect(try DiscordToken.load(environment: [:], envFile: file.path) == "file-token")
}
