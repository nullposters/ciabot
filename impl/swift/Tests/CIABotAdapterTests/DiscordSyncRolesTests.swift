import CIABotCore
import DiscordBM
import Testing
@testable import CIABot

@Test func swiftHandshakeRejectsChannelInAnotherServer() async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy",
        "CIABOT_SYNC_ROLE_GUILD": "12345",
        "CIABOT_SYNC_CHANNEL": "67890",
        "CIABOT_SYNC_PEERS": "99",
        "CIABOT_SYNC_ROLES": "none"
    ])
    let scope = try #require(settings.syncRoles)
    let client = RecordingDiscordClient([
        .init(200, json: #"{"id":"67890","guild_id":"54321","type":0}"#)
    ])
    await DiscordSyncRoles(client: client, settings: scope, bot: 100, diagnostic: { _ in }).run()
    let calls = await client.calls
    #expect(calls.count == 1)
    #expect(calls.first?.files.isEmpty == true)
}
