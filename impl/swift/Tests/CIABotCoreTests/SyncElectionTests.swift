import Testing
@testable import CIABotCore

@Suite struct SyncElectionTests {
    struct Catalog: Decodable {
        struct Row: Decodable, CustomTestStringConvertible {
            let name, message: String
            let bot, want: String?
            let peers: [String], statuses: [String: String], act: Bool
            enum CodingKeys: String, CodingKey { case bot = "self", name, message, want, peers, statuses, act }
            var testDescription: String { name }
        }
        let acting: [Row]
    }

    @Test(arguments: try SharedFixtures.load("sync.json", as: Catalog.self).acting)
    func election(_ row: Catalog.Row) throws {
        let bot = try #require(row.bot.flatMap(UInt64.init))
        let message = try #require(UInt64(row.message))
        let online = try Set(row.peers.filter { row.statuses[$0] == "online" }.map { try #require(UInt64($0)) })
        let expected = try row.want.map { try #require(UInt64($0)) }
        let winner = SyncElection.winner(message: message, bot: bot, act: row.act, onlinePeers: online)
        #expect(winner == expected)
        #expect((winner == bot) == (expected == bot))
    }

    @Test func tieGoesToLowestID() {
        #expect(SyncElection.winner(candidates: [UInt64.max, UInt64.max - 1]) { _ in 42 } == UInt64.max - 1)
        #expect(SyncElection.winner(message: 42, bot: 1, act: false, onlinePeers: [1]) == nil)
    }
}
