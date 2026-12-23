import CIABotCore
import DiscordBM
import Foundation
import Testing
@testable import CIABot

struct SyncPushReceiptTests {
    private func settings() throws -> StartupSettings {
        try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "CIABOT_DB": ":memory:",
            "CIABOT_SYNC_CHANNEL": "1", "CIABOT_SYNC_PEERS": "9"])
    }

    @Test("Only a confirmed deletion frees the next push in a quiet channel", arguments: [10008, 10003, 50001])
    func deletedReceipt(code: Int) async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            switch call.request.endpoint {
            case .api(.listMessages):
                let cursor = call.request.queries.first { $0.0 == "after" }?.1
                if await channel.uploads.count == 2, cursor != "102" {
                    return .init(json: "[\(historyMessage(102, author: 3))]")
                }
                return .init(json: "[]")
            case let .api(.getMessage(channel, message)):
                #expect(channel.rawValue == "1" && message.rawValue == "101")
                return .init(code == 50001 ? 403 : 404, json: #"{"code":\#(code),"message":"Unavailable"}"#)
            default: return try await channel.respond(call)
            }
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3, download: channel.download,
                               sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        try #require(await sync.ready() == 2)
        await #expect(throws: TransferError.self) { try await sync.push(guild: 2) }
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 100)
        if code == 10008 {
            #expect(try await sync.push(guild: 2))
            #expect(try await store.syncCursor(guild: 2, channel: 1) == 102)
        } else {
            await #expect(throws: (any Error).self) { try await sync.push(guild: 2) }
        }
        #expect(await channel.uploads.count == (code == 10008 ? 2 : 1))
        await sync.shutdown()
        try await store.close()
    }

    @Test("A committed snapshot succeeds even if a later attachment on its page is unavailable")
    func committedReceiptBeforeGap() async throws {
        let config = try settings()
        let store = try await GuildStore.open(settings: config)
        try await store.observe(2)
        try await store.startSync(guild: 2, channel: 1, startingAfter: 100)
        let channel = TestSyncChannel()
        let client = RecordingDiscordClient { call in
            let reply = try await channel.respond(call)
            if case .api(.createMessage) = call.request.endpoint {
                await channel.appendPeerPost(Data(#"{"ciabot_sync":1,"server":"2","events":[]}"#.utf8))
            }
            return reply
        }
        let sync = DiscordSync(client: client, store: store, settings: config, bot: 3,
                               download: { address, limit in
                                   if address.hasSuffix("/102") { throw URLError(.timedOut) }
                                   return try await channel.download(address, limit: limit)
                               }, sleep: { try await Task.sleep(for: .seconds(600)) }, diagnostic: { _ in })
        try #require(await sync.ready() == 2)
        #expect(try await sync.push(guild: 2))
        #expect(try await store.syncCursor(guild: 2, channel: 1) == 101)
        await #expect(throws: TransferError.self) { try await sync.push(guild: 2) }
        #expect(await channel.uploads.count == 1)
        await sync.shutdown()
        try await store.close()
    }
}
