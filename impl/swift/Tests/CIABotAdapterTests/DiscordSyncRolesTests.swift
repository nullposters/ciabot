import CIABotCore
import DiscordBM
import Foundation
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

@Test func swiftRoleRecheckRetainsPeerClaimsAndHistoryCursorUntilLeaseExpiry() async throws {
    let settings = try StartupSettings(environment: [
        "DISCORD_TOKEN": "dummy",
        "CIABOT_SYNC_ROLE_GUILD": "2",
        "CIABOT_SYNC_CHANNEL": "1",
        "CIABOT_SYNC_PEERS": "9",
        "CIABOT_SYNC_ROLES": "video"
    ])
    let scope = try #require(settings.syncRoles)
    let start = Date(timeIntervalSince1970: 1_800_000_000)
    let clock = RolePollClock(start)
    let peer = SyncRoleProtocol.firstID(at: start - SyncRoleProtocol.lease + 1)
    let local = SyncRoleProtocol.firstID(at: start)
    let page = "[\(historyMessage(Int(peer), filename: SyncRoleProtocol.filename))]"
    let client = RecordingDiscordClient([
        .init(200, json: historyMessage(Int(local), author: 100, filename: SyncRoleProtocol.filename)),
        .init(200, json: page),
        .lostResponse,
        .init(200, json: page),
        .lostResponse
    ])
    let (messages, log) = AsyncStream<String>.makeStream()
    let (fetched, downloads) = AsyncStream<String>.makeStream()
    let body = try SyncRoleProtocol.encode(guild: 2, channel: 1, roles: [.dossiers, .video])
    let roles = DiscordSyncRoles(client: client, settings: scope, bot: 100, download: { address, _ in
        downloads.yield(address)
        return body
    }, now: clock.now, sleep: { throw CancellationError() }, diagnostic: { log.yield($0) })

    // A permission recheck starts a new polling task on the same observer.
    for _ in 0..<3 { await roles.run(validatedGuild: 2) }
    clock.advance(by: 1)
    await roles.run(validatedGuild: 2)
    log.finish()
    downloads.finish()

    var diagnostics: [String] = []
    for await message in messages { diagnostics.append(message) }
    #expect(diagnostics == [
        "Sync roles: announced video.",
        "Sync roles: resolved video=9 dossiers=9.",
        "Sync roles: could not read announcements.",
        "Sync roles: could not read announcements.",
        "Sync roles: resolved video=100 dossiers=unclaimed."
    ])
    var addresses: [String] = []
    for await address in fetched { addresses.append(address) }
    #expect(addresses == ["https://cdn.discordapp.com/attachments/1/\(peer)"])
}

private final class RolePollClock: @unchecked Sendable {
    private let lock = NSLock()
    private var instant: Date

    init(_ instant: Date) { self.instant = instant }
    func now() -> Date { lock.withLock { instant } }
    func advance(by seconds: TimeInterval) { lock.withLock { instant += seconds } }
}
