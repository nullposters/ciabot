import Foundation
import Testing
@testable import CIABotCore

@Test func syncRoleWireMatchesGoAndPython() throws {
    let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    let fixture = try Data(contentsOf: root.appendingPathComponent("spec/roles-v1.json"))
    #expect(SyncRoleProtocol.decode(fixture, guild: 12345, channel: 67890) == [.dossiers, .video])
    #expect(SyncRoleProtocol.decode(fixture, guild: 99, channel: 67890) == nil)
    #expect(SyncRoleProtocol.decode(fixture, guild: 12345, channel: 99) == nil)
    let observer = try SyncRoleProtocol.encode(guild: 12345, channel: 67890, roles: [])
    #expect(SyncRoleProtocol.decode(observer, guild: 12345, channel: 67890) == [])

    let json = try #require(String(data: fixture, encoding: .utf8))
    for invalid in [
        json.replacingOccurrences(of: "1,", with: "2,"),
        json.replacingOccurrences(of: "1,", with: "true,"),
        json.replacingOccurrences(of: "\"video\"", with: "\"dossiers\""),
        json.replacingOccurrences(of: "\"video\"", with: "\"future\""),
        String(repeating: " ", count: 1025) + json
    ] {
        #expect(SyncRoleProtocol.decode(Data(invalid.utf8), guild: 12345, channel: 67890) == nil)
    }
}

@Test func syncRoleResolutionRespectsReplacementAndExpiration() {
    let now = Date(timeIntervalSince1970: 1_800_000_000)
    let early = SyncRoleProtocol.firstID(at: now - 120)
    let late = SyncRoleProtocol.firstID(at: now - 60)
    var registry = SyncRoleRegistry()
    registry.observe(author: 99, message: early, roles: [.video])
    registry.observe(author: 10, message: early, roles: [.video, .dossiers])
    #expect(registry.owners(at: now) == [.video: 10, .dossiers: 10])
    registry.observe(author: 10, message: late, roles: [])
    registry.observe(author: 10, message: early, roles: [.video, .dossiers])
    #expect(registry.owners(at: now) == [.video: 99])
    #expect(registry.owners(at: now + 480).isEmpty)
}

@Test func swiftObserverRequiresExplicitScope() throws {
    var environment = ["DISCORD_TOKEN": "dummy"]
    #expect(try StartupSettings(environment: environment).syncRoles == nil)
    environment["CIABOT_SYNC_ROLES"] = "none"
    #expect(throws: StartupSettings.ValidationError.invalidSyncRoleScope) {
        try StartupSettings(environment: environment)
    }
    environment["CIABOT_SYNC_ROLE_GUILD"] = "12345"
    environment["CIABOT_SYNC_CHANNEL"] = "67890"
    environment["CIABOT_SYNC_PEERS"] = " 90, 91 "
    let observer = try #require(StartupSettings(environment: environment).syncRoles)
    #expect(observer.roles.isEmpty)
    #expect(observer.guild == 12345)
    #expect(observer.channel == 67890)
    #expect(observer.peers == [90, 91])
    environment["CIABOT_SYNC_ROLES"] = "video,video"
    #expect(throws: StartupSettings.ValidationError.invalidSyncRoles) {
        try StartupSettings(environment: environment)
    }
}
