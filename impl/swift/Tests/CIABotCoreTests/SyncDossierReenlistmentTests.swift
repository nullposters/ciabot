import Foundation
import Testing
@testable import CIABotCore

struct SyncDossierReenlistmentTests {
    private static let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var source: UInt64 { SyncRoleProtocol.firstID(at: Self.now) }

    enum PeerChange: CaseIterable { case forget, record, reenlistAndRecord, baselineRecord }

    @Test("A record after a paired enlistment leaves later peer changes intact",
          arguments: PeerChange.allCases, [false, true])
    func interleavedChange(_ change: PeerChange, recordDuringUpload: Bool) async throws {
        let now = Self.now
        let senderDB = try TemporaryGuildDatabase()
        let peerDB = try TemporaryGuildDatabase()
        defer {
            try? FileManager.default.removeItem(at: senderDB.directory)
            try? FileManager.default.removeItem(at: peerDB.directory)
        }
        try await senderDB.withStore { sender in
            try await peerDB.withStore { peer in
                let enlist = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
                let forget = SyncEvent.dossier(user: 8, enlisted: nil, days: nil)
                for store in [sender, peer] {
                    try await store.observe(1)
                    try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
                    try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
                    try await store.applySync(.init(events: [enlist]), guild: 1, channel: 2, message: 1, now: now)
                }
                if change != .baselineRecord {
                    let old = try #require(try await peer.enlistment(for: 1, user: 8))
                    try #require(try await peer.recordDossier(old, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                                             scored: false, interest: nil, messageID: source) { _ in true })
                }
                try #require(try await sender.forget(for: 1, user: 8))
                try #require(try await sender.enlist(for: 1, user: 8, at: now) { _ in true })
                let fresh = try #require(try await sender.enlistment(for: 1, user: 8))
                if recordDuringUpload { _ = try await sender.prepareSyncDelivery(guild: 1, now: now) }
                try #require(try await sender.recordDossier(fresh, at: now, channel: 8, replyAuthor: nil, redacted: false,
                                                           scored: false, interest: nil, messageID: source) { _ in true })

                let pair = try #require(try await sender.nextSyncBatch(guild: 1, now: now))
                let declaration = try #require(SyncEnvelope.decode(pair.data, guild: 1))
                try #require(declaration.events.count == 2)
                await sender.acknowledgeSync(pair, message: 2)
                try await sender.applySync(declaration, guild: 1, channel: 2, message: 2, now: now, isSelf: true)
                if change != .baselineRecord {
                    try await peer.applySync(declaration, guild: 1, channel: 2, message: 2, now: now)
                }
                #expect(try await peer.nextSyncBatch(guild: 1, now: now) == nil)

                let batch = try #require(try await sender.nextSyncBatch(guild: 1, now: now))
                let bytes = try #require(try await sender.syncUploadData(for: batch, uncertain: false))
                let delayed = try #require(SyncEnvelope.decode(bytes, guild: 1))
                #expect(delayed.events.count == 1)
                guard case .record(8, let message, _, _) = delayed.events.first else {
                    Issue.record("Expected the delayed batch to contain the source record")
                    return
                }
                #expect(message == source)
                let day = try GuildStore.day(at: now)
                var totals = DossierTotals(messages: 1)
                totals.channels["9"] = 1
                let laterRecord = SyncEvent.record(user: 8, message: source + 1, day: day, totals: totals)
                let intervening: [SyncEvent] = switch change {
                case .forget: [forget]
                case .record, .baselineRecord: [laterRecord]
                case .reenlistAndRecord: [forget, enlist, laterRecord]
                }
                for store in [sender, peer] {
                    try await store.applySync(.init(events: intervening), guild: 1, channel: 2, message: 3, now: now)
                }

                await sender.acknowledgeSync(batch, message: 4)
                for store in [sender, peer] {
                    try await store.applySync(delayed, guild: 1, channel: 2, message: 4, now: now, isSelf: store === sender)
                    try await store.applySync(delayed, guild: 1, channel: 2, message: 5, now: now, isSelf: store === sender)
                    let dossier = try await store.dossier(for: 1, user: 8, now: now)
                    switch change {
                    case .forget:
                        #expect(dossier == nil)
                    case .record, .baselineRecord:
                        #expect(dossier?.days[day]?.messages == 2)
                        #expect(dossier?.days[day]?.channels == ["8": 1, "9": 1])
                    case .reenlistAndRecord:
                        #expect(dossier?.days[day]?.messages == 1)
                        #expect(dossier?.days[day]?.channels == ["9": 1])
                    }
                }
            }
        }
    }
}
