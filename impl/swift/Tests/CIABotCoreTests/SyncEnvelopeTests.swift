import Foundation
import Testing
@testable import CIABotCore

@Suite struct SyncEnvelopeTests {
    let bot = UInt64.max

    @Test func origin() {
        #expect(SyncEnvelope.accepts(author: bot, bot: bot, peers: [], isBot: true, webhook: false))
        #expect(SyncEnvelope.accepts(author: 2, bot: bot, peers: [2], isBot: true, webhook: false))
        #expect(!SyncEnvelope.accepts(author: 2, bot: bot, peers: [], isBot: true, webhook: false))
        #expect(!SyncEnvelope.accepts(author: 2, bot: bot, peers: [2], isBot: false, webhook: false))
        #expect(!SyncEnvelope.accepts(author: bot, bot: bot, peers: [], isBot: true, webhook: true))
        #expect(SyncEnvelope.matches(channel: 1, configuredChannel: 1, filenames: ["sync.json"]))
        #expect(!SyncEnvelope.matches(channel: 2, configuredChannel: 1, filenames: ["sync.json"]))
        #expect(!SyncEnvelope.matches(channel: 1, configuredChannel: 1, filenames: ["roles-v1.json", "sync.json"]))
    }

    @Test func limitsAndScope() throws {
        func envelope(_ n: Int) -> Data {
            Data(#"{"ciabot_sync":1,"server":"1","events":["#.utf8)
                + Data(Array(repeating: "{}", count: n).joined(separator: ",").utf8) + Data("]}".utf8)
        }
        #expect(SyncEnvelope.decode(envelope(1_000), guild: 1)?.events.count == 1_000)
        #expect(SyncEnvelope.decode(envelope(1_001), guild: 1) == nil)
        #expect(SyncEnvelope.decode(envelope(1), guild: 2) == nil)
        #expect(SyncEnvelope.decode(Data([0xff]), guild: 1) == nil)
        #expect(SyncEnvelope.decode(envelope(0) + Data(repeating: 32, count: ActivityDataFile.maxBytes), guild: 1) == nil)
        #expect(SyncEnvelope.decode(Data(#"{"ciabot_sync":true,"server":"1","events":[]}"#.utf8), guild: 1) == nil)
        #expect(SyncEnvelope.decode(Data(#"{"ciabot_sync":1,"server":"1","events":[],}"#.utf8), guild: 1) == nil)
    }

    @Test func preservesPositionsAndExplicitNulls() throws {
        let bytes = Data(#"""
        {"ciabot_sync":1,"server":"1","events":[
          {"type":"raads","user":"1"},{"type":"future"},{"type":"count","tally":"a","user":"18446744073709551615","message":"18446744073709551614","at":27.125},
          {"type":"raads","user":"1","score":false},{"type":"raads","user":"1","score":null}]}
        """#.utf8)
        let events = try #require(SyncEnvelope.decode(bytes, guild: 1)).events
        guard events.count == 5, case .invalid = events[0], case .unknown = events[1],
              case let .count(tally, user, message, at) = events[2], case .invalid = events[3],
              case .raads(1, nil) = events[4] else { Issue.record("Lost the event positions"); return }
        #expect(tally == "a" && user == UInt64.max && message == UInt64.max - 1 && at.timeIntervalSince1970 == 27.125)
    }

    @Test func pushCanExceedLimitAfterEscapingSettings() throws {
        let time = Date(timeIntervalSince1970: 42)
        let label = String(repeating: "x", count: ActivityDataFile.maxBytes - 24_000)
        let totals = DossierTotals(messages: 1, interests: [label: 1])
        let data = ActivityDataFile(dossiers: [1: .init(enlistedAt: time, days: [0: totals])])
        #expect(try data.encode().count < ActivityDataFile.maxBytes)
        let settings = "format = 1\n# " + String(repeating: "\\", count: 14_000)
        let refusal = try #require(throws: TransferError.self) {
            try SyncEnvelope.encode(guild: 1, events: [.state(settings: settings, data: data)])
        }
        #expect(refusal.description.contains("Sync attachment exceeds 8 MiB"))
    }

    @Test func roundTrip() throws {
        let date = Date(timeIntervalSince1970: 1765000000.5)
        var totals = DossierTotals(messages: 2)
        totals.interests["é"] = 1
        totals.interests["e\u{301}"] = 2
        let days = [1: totals], counts = [bot: TallyCount(total: UInt64.max, lastCountedAt: date)]
        let file = ActivityDataFile(pause: .cleared, tallies: ["js": counts], dossiers: [bot: .init(enlistedAt: date, days: days)], raads: [bot: 0])
        let events: [SyncEvent] = [.count(tally: "js", user: bot, message: bot - 1, at: date), .record(user: bot, message: bot - 1, day: 1, totals: totals),
            .settings("format = 1"), .pause(.until(date)), .counts(tally: "js", counts: counts), .dossier(user: bot, enlisted: date, days: days),
            .dossier(user: 1, enlisted: nil, days: nil), .raads(user: bot, score: 0), .raads(user: 2, score: nil), .state(settings: "format = 1", data: file)]
        let bytes = try SyncEnvelope.encode(guild: bot, events: events)
        let decoded = try #require(SyncEnvelope.decode(bytes, guild: bot))
        #expect(try SyncEnvelope.encode(guild: bot, events: decoded.events) == bytes)
    }
}
