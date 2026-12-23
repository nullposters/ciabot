import Foundation
import SQLiteNIO
import Testing
@testable import CIABotCore

struct SyncChangesTests {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var source: UInt64 { SyncRoleProtocol.firstID(at: now) }

    private func withSync(_ body: (GuildStore) async throws -> Void) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) { $0.dossiersEnabled = true }
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await body(store)
        }
    }

    private func take(_ store: GuildStore, message: UInt64? = nil) async throws -> [SyncEvent] {
        let pending = try await store.nextSyncBatch(guild: 1, now: now)
        let batch = try #require(pending)
        let envelope = try #require(SyncEnvelope.decode(batch.data, guild: 1))
        await store.acknowledgeSync(batch, message: message)
        return envelope.events
    }

    @Test("A withdrawal during the ordinary uploads invalidates an unsent push", arguments: [false, true])
    func withdrawalDuringPush(score: Bool) async throws {
        try await withSync { store in
            try await store.setRaadsScore(75, for: 1, user: 8)
            try await store.enlist(for: 1, user: 8, at: now) { _ in true }
            let delivery = try await store.prepareSyncDelivery(guild: 1, now: now, push: true)
            try #require(!delivery.batches.isEmpty)
            try await store.setRaadsScore(80, for: 1, user: 10)
            #expect(try await store.syncSnapshotData(for: delivery) == delivery.snapshot)
            if score {
                try await store.forgetRaadsScore(for: 1, user: 8)
                try await store.setRaadsScore(12, for: 1, user: 8)
            } else {
                try await store.forget(for: 1, user: 8)
                try await store.enlist(for: 1, user: 8, at: now) { _ in true }
            }
            for batch in delivery.batches { await store.acknowledgeSync(batch) }
            await #expect(throws: TransferError.self) { try await store.syncSnapshotData(for: delivery) }
            let fresh = try await store.prepareSyncDelivery(guild: 1, now: now, push: true)
            #expect(try await store.syncSnapshotData(for: fresh) == fresh.snapshot)
        }
    }

    @Test("A later batch refreshes a superseded score before its first POST")
    func refreshUnsentScore() async throws {
        try await withSync { store in
            let user: UInt64 = 2_000
            var file = ActivityDataFile()
            file.raads = Dictionary(uniqueKeysWithValues: (1_000...user).map { ($0, 8) })
            _ = try await store.importActivity(file, for: 1, now: now, apply: true)
            let delivery = try await store.prepareSyncDelivery(guild: 1, now: now)
            try #require(delivery.batches.count == 2)
            let first = delivery.batches[0]
            let later = delivery.batches[1]
            #expect(try await store.syncUploadData(for: first, uncertain: false) == first.data)
            try #require(try await store.forgetRaadsScore(for: 1, user: user))
            await store.acknowledgeSync(first)

            let bytes = try #require(try await store.syncUploadData(for: later, uncertain: false))
            let envelope = try #require(SyncEnvelope.decode(bytes, guild: 1))
            try #require(envelope.events.count == 1)
            guard case .raads(user, nil) = envelope.events[0] else {
                Issue.record("The first POST of the later batch must carry the deletion")
                return
            }
            try await store.setRaadsScore(240, for: 1, user: user)
            #expect(try await store.syncUploadData(for: later, uncertain: true) == bytes)
            await store.acknowledgeSync(later)
            let following = try await take(store)
            try #require(following.count == 1)
            guard case .raads(user, 240) = following[0] else {
                Issue.record("The next pass must retain the newer score")
                return
            }
        }
    }

    @Test("Retrying a refused upload omits withdrawn dossier days", arguments: [false, true])
    func withdrawnDossierBeforeRetry(reenlist: Bool) async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            let withdrawn = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 42)])
            let retained = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 10)])
            let fresh = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 2)])
            _ = try await store.importActivity(.init(dossiers: [8: withdrawn, 9: retained]), for: 1, now: now, apply: true)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            #expect(try await store.syncUploadData(for: batch, uncertain: false) == batch.data)
            let original = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            try #require(original.events.count == 2)
            guard case .dossier(8, now, let originalDays) = original.events[0] else {
                Issue.record("The first upload should carry the imported dossier")
                return
            }
            #expect(originalDays == withdrawn.days)
            try await store.rejectSyncUpload(batch)
            try #require(try await store.forget(for: 1, user: 8))
            if reenlist {
                _ = try await store.importActivity(.init(dossiers: [8: fresh]), for: 1, now: now, apply: true)
            }

            let bytes = try #require(try await store.syncUploadData(for: batch, uncertain: false))
            let retry = try #require(SyncEnvelope.decode(bytes, guild: 1))
            try #require(retry.events.count == 1)
            guard case .dossier(9, now, let retainedDays) = retry.events[0] else {
                Issue.record("The retry should carry only the other user's dossier")
                return
            }
            #expect(retainedDays == retained.days)
            #expect(try await store.syncUploadData(for: batch, uncertain: true) == bytes)
            await store.acknowledgeSync(batch, message: 3)

            let deletion = try await take(store)
            try #require(deletion.count == (reenlist ? 2 : 1))
            guard case .dossier(8, nil, nil) = deletion[0] else {
                Issue.record("The following batch should carry the deletion")
                return
            }
            if reenlist {
                guard case .dossier(8, now, nil) = deletion[1],
                      case .dossier(8, now, let days)? = try await take(store).first else {
                    Issue.record("Expected the new enlistment and its imported days")
                    return
                }
                #expect(days == fresh.days)
            }
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("A withdrawn dossier waits for receipt resolution before the empty batch is skipped")
    func withdrawnDossierAwaitingReceipt() async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            let snapshot = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 42)])
            _ = try await store.importActivity(.init(dossiers: [8: snapshot]), for: 1, now: now, apply: true)
            let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            #expect(try await store.syncUploadData(for: batch, uncertain: false) == batch.data)
            try #require(try await store.forget(for: 1, user: 8))
            await #expect(throws: TransferError.self) {
                try await store.syncUploadData(for: batch, uncertain: true)
            }
            #expect(try await store.nextSyncBatch(guild: 1, now: now)?.data == batch.data)

            try await store.rejectSyncUpload(batch)
            #expect(try await store.syncUploadData(for: batch, uncertain: false) == nil)
            await store.acknowledgeSync(batch)
            let deletion = try await take(store)
            try #require(deletion.count == 1)
            guard case .dossier(8, nil, nil) = deletion[0] else {
                Issue.record("The skipped retry should leave the deletion queued")
                return
            }
        }
    }

    @Test("Only confirmed imports and committed edits in the active guild produce replacements")
    func confirmedWrites() async throws {
        try await withSync { store in
            try await store.observe(99)
            try await store.setRaadsScore(3, for: 99, user: 4)
            let settings = try SettingsImport(Data("format=1\nenabled=false".utf8))
            let inventory = GuildInventory(channels: [], roles: [], stickers: [])
            _ = try await settings.process(store: store, guild: 1, inventory: inventory, apply: false)
            var data = ActivityDataFile()
            data.tallies = ["js": [8: .init(total: 4, lastCountedAt: now)]]
            data.dossiers = [8: .init(enlistedAt: now, days: [try GuildStore.day(at: now): .init(messages: 9)])]
            data.raads = [8: 0]
            data.pause = .forever
            _ = try await store.importActivity(data, for: 1, now: now, apply: false)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
            _ = try await settings.process(store: store, guild: 1, inventory: inventory, apply: true)
            _ = try await store.importActivity(data, for: 1, now: now, apply: true)
            let events = try await take(store)
            try #require(events.count == 5)
            guard case .settings(let text) = events[0], case .counts("js", let counts) = events[1],
                  case .dossier(8, now, let days) = events[2], case .pause(.forever) = events[3],
                  case .raads(8, 0) = events[4] else { Issue.record("Unexpected import batch"); return }
            #expect(text.contains("enabled = false"))
            #expect(counts == data.tallies?["js"])
            #expect(days == data.dossiers?[8]?.days)
            try await store.resetTally("js", for: 1)
            try await store.forget(for: 1, user: 8)
            _ = try await store.forgetRaadsScore(for: 1, user: 8)
            try await store.updateSettings(for: 1) { $0.pausedForever = false }
            let deletions = try await take(store)
            try #require(deletions.count == 4)
            guard case .counts("js", let empty) = deletions[0], case .dossier(8, nil, nil) = deletions[1],
                  case .pause(.cleared) = deletions[2], case .raads(8, nil) = deletions[3] else {
                Issue.record("Missing deletion or reset"); return
            }
            #expect(empty.isEmpty)
            try await store.deleteTally("js", for: 1)
            let deleted = try await take(store)
            guard case .settings(let document) = deleted.first else { Issue.record("No deletion"); return }
            #expect(document.contains("tallies = []"))
            await store.stopSync()
            try await store.setRaadsScore(42, for: 1, user: 8)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("A channel mode import keeps the same policy after sync readback",
          arguments: [ChannelMode.allow, .deny], [false, true])
    func channelPolicyReadback(mode: ChannelMode, hasChannels: Bool) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let channels: [UInt64] = hasChannels ? [81] : []
        let initialMode: ChannelMode = hasChannels ? .deny : .all
        let expectedMode: ChannelMode = hasChannels ? mode : .all
        let inventory = GuildInventory(channels: [81], roles: [], stickers: [])
        let file = try SettingsImport(Data("""
        format = 1
        channel_mode = "\(mode.rawValue)"
        channels_cover = "everything"
        """.utf8))
        try await db.withStore { store in
            try await store.observe(1)
            try await store.updateSettings(for: 1) {
                $0.channels = channels
                $0.channelMode = initialMode
            }
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            var expectedChanges: [String] = []
            if expectedMode != initialMode { expectedChanges.append("channel_mode → \"\(expectedMode.rawValue)\"") }
            expectedChanges.append("channels_cover → \"everything\"")
            let preview = try await file.process(store: store, guild: 1, inventory: inventory, apply: false)
            #expect(preview.changes == expectedChanges)
            #expect(try await store.settings(for: 1).channelsCover == .redaction)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)

            let applied = try await file.process(store: store, guild: 1, inventory: inventory, apply: true)
            #expect(applied.changes == expectedChanges)
            let confirmed = try await store.settings(for: 1)
            #expect(confirmed.channelMode == expectedMode)
            #expect(confirmed.channels == channels)
            #expect(confirmed.channelsCover == .everything)
            let exported = try await SettingsFile.export(store: store, guild: 1)

            let events = try await take(store, message: 10)
            try #require(events.count == 1)
            guard case .settings(let document) = events[0] else { Issue.record("Missing settings replacement"); return }
            #expect(Data(document.utf8) == exported)
            let skipped = try await store.applySync(.init(events: events), guild: 1, channel: 2, message: 10,
                                                    now: now, inventory: inventory, isSelf: true)
            #expect(skipped.isEmpty)
            #expect(try await SettingsFile.export(store: store, guild: 1) == exported)
        }
    }

    @Test("A reset cannot erase the cooldown of a credit made during its upload", arguments: [false, true])
    func cooldownAcrossReset(creditPosted: Bool) async throws {
        try await withSync { store in
            try await store.createTally(.init(name: "slow", words: [.init(text: "js")], reaction: "👀",
                                              cooldownSeconds: 60), for: 1)
            let settings = try await take(store)
            try await store.applySync(.init(events: settings), guild: 1, channel: 2, message: 1, now: now, isSelf: true)
            try await store.resetTally("slow", for: 1)
            let reset = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            let envelope = try #require(SyncEnvelope.decode(reset.data, guild: 1))
            let first = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now, messageID: source)
            try #require(first.count != nil)
            await store.acknowledgeSync(reset, message: 2)
            var credits = [SyncEvent]()
            if creditPosted { credits = try await take(store, message: 3) }
            try await store.applySync(envelope, guild: 1, channel: 2, message: 2, now: now, isSelf: true)
            let second = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now + 2, messageID: source + 1)
            #expect(second.count == nil)
            if !creditPosted { credits = try await take(store, message: 3) }
            try await store.applySync(.init(events: credits), guild: 1, channel: 2, message: 3, now: now, isSelf: true)
            #expect(try await store.leaderboard("slow", for: 1).entries.map(\.count) == [1])
            let later = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now + 60, messageID: source + 2)
            #expect(later.count?.total == 2)
        }
    }

    @Test("One message can credit two tallies and a dossier, and cooldown and duplicate checks are independent")
    func localAndRemote() async throws {
        try await withSync { store in
            try await store.createTally(.init(name: "slow", words: [.init(text: "js")], reaction: "👀", cooldownSeconds: 60), for: 1)
            try await store.enlist(for: 1, user: 8, at: now) { _ in true }
            let token = try #require(try await store.enlistment(for: 1, user: 8))
            for name in ["js", "slow"] {
                _ = try await store.recordMatch(name, for: 1, originalAuthorID: 8, at: now, messageID: source)
            }
            let suppressed = try await store.recordMatch("slow", for: 1, originalAuthorID: 8, at: now, messageID: source + 1)
            #expect(suppressed.count == nil)
            for id in [source, source + 1, source] {
                try await store.recordDossier(token, at: now, channel: 11, replyAuthor: 99, redacted: false, scored: true,
                                              interest: "art", messageID: id) { _ in true }
            }
            try await store.setRaadsScore(11, for: 1, user: 8)
            let declarations = try await take(store)
            try #require(declarations.count == 2)
            guard case .dossier(8, now, nil) = declarations[0], case .settings = declarations[1] else {
                Issue.record("New definitions must precede dependent deltas"); return
            }
            try await store.applySync(.init(events: declarations), guild: 1, channel: 2, message: 9, now: now, isSelf: true)
            let deltas = try await take(store)
            try #require(deltas.count == 5)
            guard case .count("js", 8, source, now) = deltas[0], case .count("slow", 8, source, now) = deltas[1],
                  case .record(8, source, _, let first) = deltas[2], case .record(8, _, _, let second) = deltas[3],
                  case .raads(8, 11) = deltas[4] else { Issue.record("Unexpected delta ordering"); return }
            #expect(first == second)
            #expect(first.messages == 1 && first.channels == ["11": 1] && first.replies == ["99": 1])
            try await store.applySync(.init(events: deltas), guild: 1, channel: 2, message: 10, now: now, isSelf: true)
            try await store.applySync(.init(events: [
                .count(tally: "js", user: 8, message: source + 3, at: now),
                .record(user: 8, message: source + 3, day: try GuildStore.day(at: now), totals: first)
            ]), guild: 1, channel: 2, message: 11, now: now)
            let duplicate = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source + 3)
            #expect(duplicate.count == nil)
            let recorded = try await store.recordDossier(token, at: now, channel: 11, replyAuthor: nil, redacted: false,
                                                         scored: false, interest: nil, messageID: source + 3) { _ in true }
            #expect(!recorded)
            let saved = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(saved.tallies?["js"]?[8]?.total == 2)
            #expect(saved.tallies?["slow"]?[8]?.total == 1)
            #expect(saved.dossiers?[8]?.days.values.first?.messages == 3)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("A record queued after a dossier import is remembered before the final days replacement")
    func importedDossierReplay() async throws {
        try await withSync { sender in
            try await withSync { peer in
                let day = try GuildStore.day(at: now)
                let file = ActivityDataFile(dossiers: [8: .init(enlistedAt: now, days: [day: .init(messages: 3)])])
                _ = try await sender.importActivity(file, for: 1, now: now, apply: true)
                let token = try #require(try await sender.enlistment(for: 1, user: 8))
                try await sender.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                               scored: false, interest: nil, messageID: source) { _ in true }

                let declaration = try await take(sender)
                let changes = try await take(sender)
                try #require(declaration.count == 1 && changes.count == 2)
                guard case .dossier(8, now, nil) = declaration[0],
                      case .record(8, source, _, _) = changes[0],
                      case .dossier(8, now, .some) = changes[1] else {
                    Issue.record("Expected consent, then the record and the imported days")
                    return
                }
                for store in [sender, peer] {
                    try await store.applySync(.init(events: declaration), guild: 1, channel: 2, message: 1, now: now)
                    try await store.applySync(.init(events: changes), guild: 1, channel: 2, message: 2, now: now)
                    try await store.applySync(.init(events: [changes[0]]), guild: 1, channel: 2, message: 3, now: now)
                    #expect(try await store.dossier(for: 1, user: 8, now: now)?.days[day]?.messages == 4)
                }
            }
        }
    }

    @Test("A push includes queued credits displaced by an earlier peer reset")
    func displacedSnapshot() async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            let person = SyncEvent.dossier(user: 8, enlisted: now, days: [:])
            try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
            let token = try #require(try await store.enlistment(for: 1, user: 8))
            _ = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
            try await store.recordDossier(token, at: now, channel: 11, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source) { _ in true }
            try await store.applySync(.init(events: [.counts(tally: "js", counts: [:]), person]),
                                      guild: 1, channel: 2, message: 2, now: now)
            let delivery = try await store.prepareSyncDelivery(guild: 1, now: now, push: true)
            let batch = try #require(delivery.batches.first)
            let events = try #require(SyncEnvelope.decode(batch.data, guild: 1))
            let data = try #require(delivery.snapshot)
            let snapshot = try #require(SyncEnvelope.decode(data, guild: 1))
            await store.acknowledgeSync(batch, message: 3)
            try await store.applySync(events, guild: 1, channel: 2, message: 3, now: now, isSelf: true)
            try await store.applySync(snapshot, guild: 1, channel: 2, message: 4, now: now, isSelf: true)
            let saved = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(saved.tallies?["js"]?[8]?.total == 1)
            #expect(saved.dossiers?[8]?.days[day]?.messages == 1)
        }
    }

    @Test("An earlier record consumed during a pending deletion stays forgotten on replay")
    func pendingForget() async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            let person = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
            let record = SyncEvent.record(user: 8, message: source, day: day, totals: .init(messages: 1))
            try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
            let token = try #require(try await store.enlistment(for: 1, user: 8))
            try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source + 1) { _ in true }
            try await store.forget(for: 1, user: 8)
            try await store.applySync(.init(events: [record]), guild: 1, channel: 2, message: 2, now: now)
            let deletion = try await take(store)
            try #require(deletion.count == 2)
            guard case .record = deletion[0], case .dossier(8, nil, nil) = deletion[1] else {
                Issue.record("A pending forget must follow the record without declaring consent")
                return
            }
            try await store.applySync(.init(events: deletion), guild: 1, channel: 2, message: 3, now: now, isSelf: true)
            try await store.applySync(.init(events: [person, record]), guild: 1, channel: 2, message: 4, now: now)
            #expect(try await store.dossier(for: 1, user: 8, now: now)?.days.isEmpty == true)
        }
    }

    enum FreshFile: CaseIterable { case empty, recorded, duringUpload, imported }

    @Test("A forget and a fresh file in one flush retire the peer's queued activity",
          arguments: FreshFile.allCases)
    func coalescedForget(freshFile: FreshFile) async throws {
        try await withSync { sender in
            try await withSync { peer in
                let day = try GuildStore.day(at: now)
                let person = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
                for store in [sender, peer] {
                    try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
                }
                let old = try #require(try await peer.enlistment(for: 1, user: 8))
                try #require(try await peer.recordDossier(old, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                                         scored: false, interest: nil, messageID: source) { _ in true })
                if freshFile == .recorded {
                    let previous = try #require(try await sender.enlistment(for: 1, user: 8))
                    try await sender.recordDossier(previous, at: now, channel: 8, replyAuthor: nil, redacted: false,
                                                   scored: false, interest: nil, messageID: source + 1) { _ in true }
                }
                try #require(try await sender.forget(for: 1, user: 8))
                // Identical timestamps cannot tell a new file from an ordinary update.
                if freshFile == .imported {
                    let file = ActivityDataFile(dossiers: [8: .init(enlistedAt: now, days: [day: .init(messages: 3)])])
                    _ = try await sender.importActivity(file, for: 1, now: now, apply: true)
                } else {
                    try #require(try await sender.enlist(for: 1, user: 8, at: now) { _ in true })
                }
                let fresh = try #require(try await sender.enlistment(for: 1, user: 8))
                if freshFile == .duringUpload {
                    _ = try await sender.prepareSyncDelivery(guild: 1, now: now)
                }
                if freshFile == .recorded || freshFile == .duringUpload {
                    // Both bots saw the message, but the peer still had the old file.
                    try await peer.recordDossier(old, at: now, channel: 9, replyAuthor: nil, redacted: false,
                                                 scored: false, interest: nil, messageID: source + 2) { _ in true }
                    try await sender.recordDossier(fresh, at: now, channel: 9, replyAuthor: nil, redacted: false,
                                                   scored: false, interest: nil, messageID: source + 2) { _ in true }
                }
                let expected = try #require(try await sender.dossier(for: 1, user: 8, now: now))
                var message: UInt64 = 2
                while let batch = try await sender.nextSyncBatch(guild: 1, now: now) {
                    let bytes = try #require(try await sender.syncUploadData(for: batch, uncertain: false))
                    let envelope = try #require(SyncEnvelope.decode(bytes, guild: 1))
                    await sender.acknowledgeSync(batch, message: message)
                    try await sender.applySync(envelope, guild: 1, channel: 2, message: message, now: now, isSelf: true)
                    try await peer.applySync(envelope, guild: 1, channel: 2, message: message, now: now)
                    message += 1
                }
                #expect(try await sender.enlistment(for: 1, user: 8) == fresh)
                #expect(try await peer.enlistment(for: 1, user: 8) != old)
                #expect(try await peer.nextSyncBatch(guild: 1, now: now) == nil)
                let duplicate = SyncEvent.record(user: 8, message: source, day: day, totals: .init(messages: 1))
                try await peer.applySync(.init(events: [duplicate]), guild: 1, channel: 2, message: message, now: now)
                let messages = switch freshFile {
                case .empty: 0
                case .imported: 3
                case .recorded, .duringUpload: 1
                }
                #expect(expected.days[day, default: .init()].messages == messages)
                for store in [sender, peer] {
                    #expect(try await store.dossier(for: 1, user: 8, now: now) == expected)
                }
            }
        }
    }

    @Test("A first enlistment forgotten before upload leaves its message deduplicated")
    func firstEnlistmentForgotten() async throws {
        try await withSync { sender in
            try await withSync { peer in
                try await sender.enlist(for: 1, user: 8, at: now) { _ in true }
                let original = try #require(try await sender.enlistment(for: 1, user: 8))
                try await sender.recordDossier(original, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                               scored: false, interest: nil, messageID: source) { _ in true }
                try await sender.forget(for: 1, user: 8)
                try await sender.enlist(for: 1, user: 8, at: now) { _ in true }
                var message: UInt64 = 1
                while let batch = try await sender.nextSyncBatch(guild: 1, now: now) {
                    let envelope = try #require(SyncEnvelope.decode(batch.data, guild: 1))
                    await sender.acknowledgeSync(batch, message: message)
                    try await peer.applySync(envelope, guild: 1, channel: 2, message: message, now: now)
                    message += 1
                }
                let duplicate = SyncEvent.record(user: 8, message: source, day: try GuildStore.day(at: now),
                                                 totals: .init(messages: 1))
                try await peer.applySync(.init(events: [duplicate]), guild: 1, channel: 2, message: message, now: now)
                #expect(try await peer.dossier(for: 1, user: 8, now: now)?.days.isEmpty == true)
            }
        }
    }

    @Test("The deletion and new enlistment stay in one post at the 1,000-event limit")
    func reenlistmentAtBatchLimit() async throws {
        try await withSync { store in
            let person = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
            try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
            let day = try GuildStore.day(at: now)
            try await store.transaction {
                for i in 0..<999 {
                    let record = SyncEvent.record(user: 8, message: source + UInt64(i), day: day, totals: .init(messages: 1))
                    await store.stage(.delta(record), guild: 1)
                }
            }
            try await store.forget(for: 1, user: 8)
            try await store.enlist(for: 1, user: 8, at: now) { _ in true }
            #expect(try await take(store).count == 999)
            let pair = try await take(store)
            try #require(pair.count == 2)
            guard case .dossier(8, nil, nil) = pair[0], case .dossier(8, now, nil) = pair[1] else {
                Issue.record("Expected a deletion immediately followed by a fresh enlistment")
                return
            }
        }
    }

    enum Reenlistment: CaseIterable { case local, peer, peerAfterSnapshot }

    @Test("A peer deletion retires queued records before re-enlistment",
          arguments: Reenlistment.allCases, [false, true])
    func reEnlistAfterPeerForget(reenlistment: Reenlistment, recordAgain: Bool) async throws {
        try await withSync { sender in
            try await withSync { peer in
                let person = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
                let deletion: SyncEvent
                if reenlistment == .peerAfterSnapshot {
                    let settings = try await SettingsFile.export(store: sender, guild: 1)
                    deletion = .state(settings: String(decoding: settings, as: UTF8.self), data: .init(dossiers: [:]))
                } else {
                    deletion = .dossier(user: 8, enlisted: nil, days: nil)
                }
                for store in [sender, peer] {
                    try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
                }
                let old = try #require(try await sender.enlistment(for: 1, user: 8))
                try #require(try await sender.recordDossier(old, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                                           scored: false, interest: nil, messageID: source) { _ in true })
                let day = try GuildStore.day(at: now)
                let totals = try #require(try await sender.dossier(for: 1, user: 8, now: now)?.days[day])
                let duplicate = SyncEvent.record(user: 8, message: source, day: day, totals: totals)
                for store in [sender, peer] {
                    try await store.applySync(.init(events: [deletion]), guild: 1, channel: 2, message: 2, now: now)
                    if reenlistment != .local {
                        try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 3, now: now)
                    }
                }
                // Even two enlistments with the same timestamp have distinct consent.
                if reenlistment == .local {
                    try #require(try await sender.enlist(for: 1, user: 8, at: now) { _ in true })
                }
                let fresh = try #require(try await sender.enlistment(for: 1, user: 8))
                #expect(fresh != old)
                if recordAgain {
                    try #require(try await sender.recordDossier(fresh, at: now, channel: 9, replyAuthor: nil, redacted: false,
                                                              scored: false, interest: nil, messageID: source + 1) { _ in true })
                }
                let expected = try #require(try await sender.dossier(for: 1, user: 8, now: now))
                let delivery = try await sender.prepareSyncDelivery(guild: 1, now: now, push: true)
                var sent = [SyncEvent]()
                for (offset, batch) in delivery.batches.enumerated() {
                    let message = UInt64(offset + 4)
                    let envelope = try #require(SyncEnvelope.decode(batch.data, guild: 1))
                    sent += envelope.events
                    await sender.acknowledgeSync(batch, message: message)
                    try await sender.applySync(envelope, guild: 1, channel: 2, message: message, now: now, isSelf: true)
                    try await peer.applySync(envelope, guild: 1, channel: 2, message: message, now: now)
                }
                let records = sent.compactMap { event -> UInt64? in
                    if case let .record(_, id, _, _) = event { return id }
                    return nil
                }
                #expect(records == (recordAgain ? [source + 1] : []))
                // A duplicate arriving after the declaration cannot reclaim the old local credit.
                try await sender.applySync(.init(events: [duplicate]), guild: 1, channel: 2, message: 6, now: now)
                for store in [sender, peer] {
                    #expect(try await store.dossier(for: 1, user: 8, now: now) == expected)
                }
                let bytes = try #require(delivery.snapshot)
                let snapshot = try #require(SyncEnvelope.decode(bytes, guild: 1))
                guard case .state(_, let data) = snapshot.events.first else {
                    Issue.record("Missing push snapshot")
                    return
                }
                #expect(data.dossiers?[8] == expected)
            }
        }
    }

    @Test("A rolled-back peer deletion preserves the queue and a committed one retires only that file")
    func forgetQueueCommit() async throws {
        try await withSync { store in
            let forget = SyncEvent.dossier(user: 8, enlisted: nil, days: nil)
            let people = [8, 9].map { SyncEvent.dossier(user: UInt64($0), enlisted: now, days: nil) }
            try await store.applySync(.init(events: people), guild: 1, channel: 2, message: 1, now: now)
            for user: UInt64 in [8, 9] {
                let token = try #require(try await store.enlistment(for: 1, user: user))
                try #require(try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                                          scored: false, interest: nil, messageID: source + user) { _ in true })
            }
            _ = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source + 8)
            let settings = try await SettingsFile.export(store: store, guild: 1)
            let failed = SyncEnvelope(events: [forget, .settings(String(decoding: settings, as: UTF8.self))])
            await #expect(throws: SyncInventory.Failure.unavailable) {
                try await store.applySync(failed, guild: 1, channel: 2, message: 2, now: now,
                                          inventory: SyncInventory(nil, guildFailure: .unavailable))
            }
            #expect(await store.syncSession?.deltas.count == 3)
            try await store.applySync(.init(events: [forget, people[0]]), guild: 1, channel: 2, message: 2, now: now)
            let sent = try await take(store)
            try #require(sent.count == 2)
            guard case .record(9, _, _, _) = sent[0], case .count("js", 8, _, _) = sent[1] else {
                Issue.record("Expected the other person's record and the same message's tally credit")
                return
            }
        }
    }

    @Test("A peer deletion drops queued records while a post already on Discord follows channel order",
          arguments: [false, true])
    func sentAndQueuedRecordsAfterForget(receiptKnown: Bool) async throws {
        try await withSync { sender in
            try await withSync { peer in
                let person = SyncEvent.dossier(user: 8, enlisted: now, days: nil)
                let forget = SyncEvent.dossier(user: 8, enlisted: nil, days: nil)
                for store in [sender, peer] {
                    try await store.applySync(.init(events: [person]), guild: 1, channel: 2, message: 1, now: now)
                }
                let token = try #require(try await sender.enlistment(for: 1, user: 8))
                try await sender.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                               scored: false, interest: nil, messageID: source) { _ in true }
                let posted = try #require(try await sender.nextSyncBatch(guild: 1, now: now))
                let bytes = try #require(try await sender.syncUploadData(for: posted, uncertain: false))
                let envelope = try #require(SyncEnvelope.decode(bytes, guild: 1))
                if receiptKnown { await sender.acknowledgeSync(posted, message: 4) }
                try await sender.recordDossier(token, at: now, channel: 9, replyAuthor: nil, redacted: false,
                                               scored: false, interest: nil, messageID: source + 1) { _ in true }
                for store in [sender, peer] {
                    try await store.applySync(.init(events: [forget, person]), guild: 1, channel: 2, message: 2, now: now)
                }
                if !receiptKnown { await sender.acknowledgeSync(posted, message: 4) }
                for store in [sender, peer] {
                    try await store.applySync(envelope, guild: 1, channel: 2, message: 4, now: now, isSelf: store === sender)
                    let dossier = try #require(try await store.dossier(for: 1, user: 8, now: now))
                    #expect(dossier.days.values.first?.channels == ["7": 1])
                    #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
                }
            }
        }
    }

    @Test("Rollback releases both the outbound change and the original credit marker")
    func localRollback() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await db.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    CREATE TRIGGER fail_insert BEFORE INSERT ON tally_counts
                    BEGIN SELECT RAISE(ABORT, 'write failed'); END
                    """)
            }
            await #expect(throws: (any Error).self) {
                try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
            }
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
            try await db.withSQL { sql in _ = try await sql.query("DROP TRIGGER fail_insert") }
            let retry = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
            #expect(retry.count?.total == 1)
            #expect(try await take(store).count == 1)
        }
    }

    @Test("A retry keeps identical bytes, and a stale acknowledgment or self snapshot cannot clear a later edit")
    func pushBoundary() async throws {
        try await withSync { store in
            _ = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
            #expect(try await store.syncPushData(guild: 1, now: now) == nil)
            let first = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            try await store.setRaadsScore(10, for: 1, user: 8)
            #expect(try await store.nextSyncBatch(guild: 1, now: now)?.data == first.data)
            #expect(try await store.syncPushData(guild: 1, now: now) == nil)
            await store.acknowledgeSync(first)
            let second = try #require(try await store.nextSyncBatch(guild: 1, now: now))
            await store.acknowledgeSync(first)
            #expect(try await store.nextSyncBatch(guild: 1, now: now)?.data == second.data)
            await store.acknowledgeSync(second)
            let push = try #require(try await store.syncPushData(guild: 1, now: now))
            let snapshot = try #require(SyncEnvelope.decode(push, guild: 1))
            guard case .state(_, let file) = snapshot.events.first else { Issue.record("Expected a snapshot"); return }
            #expect(file.tallies?["js"]?[8]?.total == 1)
            try await store.setRaadsScore(20, for: 1, user: 8)
            try await store.applySync(snapshot, guild: 1, channel: 2, message: 42, now: now, isSelf: true)
            #expect(try await store.raadsScore(for: 1, user: 8) == 20)
            let last = try await take(store)
            guard case .raads(8, 20) = last.first else { Issue.record("Lost the later edit"); return }
            #expect(last.count == 1)
        }
    }

    @Test("A reset supersedes a peer count but keeps the sender's next credit exactly once")
    func resetWithQueuedCount() async throws {
        try await withSync { sender in
            try await withSync { peer in
                try await sender.resetTally("js", for: 1)
                let batch = try #require(try await sender.nextSyncBatch(guild: 1, now: now))
                let reset = try #require(SyncEnvelope.decode(batch.data, guild: 1))

                // During upload, both bots credit distinct messages. The peer's post wins
                // the race to the channel, so only the sender's credit follows the reset.
                try await sender.recordMatch("js", for: 1, originalAuthorID: 8, at: now - 10, messageID: source)
                try await peer.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source + 1)
                let first = SyncEnvelope(events: try await take(peer))
                await sender.acknowledgeSync(batch)
                for store in [sender, peer] {
                    try await store.applySync(first, guild: 1, channel: 2, message: 1, now: now, isSelf: store === peer)
                    try await store.applySync(reset, guild: 1, channel: 2, message: 2, now: now, isSelf: store === sender)
                }

                let last = SyncEnvelope(events: try await take(sender))
                for store in [sender, peer] {
                    for id: UInt64 in [3, 4] {
                        try await store.applySync(last, guild: 1, channel: 2, message: id, now: now, isSelf: store === sender)
                    }
                    let saved = try await store.activityData(for: 1, includeDossiers: false, now: now)
                    #expect(saved.tallies?["js"] == [8: .init(total: 1, lastCountedAt: now - 10)])
                    #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
                }
            }
        }
    }

    @Test("An earlier peer replacement cannot swallow a local credit awaiting its channel receipt", arguments: [true, false])
    func crossedReplacement(fullState: Bool) async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            try await store.applySync(.init(events: [
                .dossier(user: 8, enlisted: now, days: nil),
                .counts(tally: "js", counts: [8: .init(total: 10, lastCountedAt: now)])
            ]), guild: 1, channel: 2, message: 1, now: now)
            let token = try #require(try await store.enlistment(for: 1, user: 8))
            let delayed = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now - 10, messageID: source)
            #expect(delayed.count == .init(total: 11, lastCountedAt: now))
            try await store.recordDossier(token, at: now, channel: 11, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source) { _ in true }
            let sent = try await take(store)
            var data = ActivityDataFile()
            let counts: [UInt64: TallyCount] = [8: .init(total: 20, lastCountedAt: now)]
            let days = [day: DossierTotals(messages: 20)]
            data.tallies = ["js": counts]
            data.dossiers = [8: .init(enlistedAt: now, days: days)]
            let settings = try await SettingsFile.export(store: store, guild: 1)
            let peer: [SyncEvent] = fullState ? [.state(settings: String(decoding: settings, as: UTF8.self), data: data)] :
                [.counts(tally: "js", counts: counts), .dossier(user: 8, enlisted: now, days: days)]
            try await store.applySync(.init(events: peer), guild: 1, channel: 2, message: 2, now: now)
            for id in 3...4 {
                try await store.applySync(.init(events: sent), guild: 1, channel: 2, message: UInt64(id), now: now, isSelf: true)
            }
            let result = try await store.activityData(for: 1, includeDossiers: true, now: now)
            #expect(result.tallies?["js"]?[8]?.total == 21)
            #expect(result.dossiers?[8]?.days[day]?.messages == 21)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("Gathered deltas split at the event and encoded attachment limits")
    func splitBatches() async throws {
        try await withSync { store in
            try await store.transaction {
                for i in 0...1_000 {
                    await store.stage(.delta(.count(tally: "js", user: 8, message: source + UInt64(i), at: now)), guild: 1)
                }
            }
            #expect(try await take(store).count == 1_000)
            #expect(try await take(store).count == 1)
            let totals = DossierTotals(messages: 1, interests: [String(repeating: "x", count: 1 << 22): 1])
            try await store.transaction {
                for id in [source, source + 1] {
                    await store.stage(.delta(.record(user: 8, message: id, day: 1, totals: totals)), guild: 1)
                }
            }
            for _ in 0..<2 {
                let batch = try #require(try await store.nextSyncBatch(guild: 1, now: now))
                #expect((1 << 22 ... ActivityDataFile.maxBytes).contains(batch.data.count))
                await store.acknowledgeSync(batch)
            }
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("A pending settings edit preserves a new peer tally's first credit or imported totals",
          arguments: [false, true])
    func pendingSettingsAndPeerCredit(importTotals: Bool) async throws {
        try await withSync { local in
            try await withSync { peer in
                let pets = try TallyDefinition(name: "pets", words: [.init(text: "dog")], reaction: "🐶")
                try await local.updateSettings(for: 1) { $0.dossiersEnabled = false }
                try await peer.createTally(pets, for: 1)
                let declaration = SyncEnvelope(events: try await take(peer, message: 1))
                let expected: UInt64 = importTotals ? 7 : 1
                if importTotals {
                    let data = ActivityDataFile(tallies: ["pets": [8: .init(total: expected, lastCountedAt: now)]])
                    _ = try await peer.importActivity(data, for: 1, now: now, apply: true)
                } else {
                    let credit = try await peer.recordMatch("pets", for: 1, originalAuthorID: 8, at: now, messageID: source)
                    try #require(credit.count?.total == 1)
                }
                let first = SyncEnvelope(events: try await take(peer, message: 2))
                for store in [local, peer] {
                    #expect(try await store.applySync(declaration, guild: 1, channel: 2, message: 1,
                                                      now: now, isSelf: store === peer).isEmpty)
                    #expect(try await store.applySync(first, guild: 1, channel: 2, message: 2,
                                                      now: now, isSelf: store === peer).isEmpty)
                }
                try await local.createTally(pets, for: 1)
                #expect(try await local.leaderboard("pets", for: 1).entries.map(\.count) == [expected])
                let settings = SyncEnvelope(events: try await take(local, message: 3))
                for store in [local, peer] {
                    try await store.applySync(settings, guild: 1, channel: 2, message: 3, now: now, isSelf: store === local)
                    #expect(try await store.leaderboard("pets", for: 1).entries.map(\.count) == [expected])
                    try await store.applySync(first, guild: 1, channel: 2, message: 4, now: now)
                    #expect(try await store.leaderboard("pets", for: 1).entries.map(\.count) == [expected])
                    #expect(try await !store.settings(for: 1).dossiersEnabled)
                }
            }
        }
    }

    @Test("Deferred peer tally credits survive reopening and honor resets", arguments: [false, true])
    func deferredPeerCountAfterRestart(reset: Bool) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        try await verifyDeferredCredit(reset: reset, on: StoreContract { try await GuildStore.open(settings: db.settings) })
    }

    func verifyDeferredCredit(reset: Bool, on db: StoreContract) async throws {
        let pets = try TallyDefinition(name: "pets", words: [.init(text: "dog")], reaction: "🐶")
        let tallies = try TallyDefinitions(TallyDefinitions.defaults.all + [pets])
        let settings = String(decoding: try SettingsFile.encode(.defaults, tallies), as: UTF8.self)
        let first = SyncEvent.count(tally: "pets", user: 8, message: source, at: now)
        let later = SyncEvent.count(tally: "pets", user: 8, message: source + 1, at: now - 10)

        try await db.withStore { store in
            try await store.observe(1)
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            try await store.updateSettings(for: 1) { $0.dossiersEnabled.toggle() }
            #expect(try await store.applySync(.init(events: [.settings(settings), first]),
                                              guild: 1, channel: 2, message: 1, now: now).isEmpty)
            if reset {
                #expect(try await store.applySync(.init(events: [.counts(tally: "pets", counts: [:])]),
                                                  guild: 1, channel: 2, message: 2, now: now).isEmpty)
            }
        }

        try await db.withStore { store in
            try await store.startSync(guild: 1, channel: 2, startingAfter: 0, now: { now })
            #expect(try await store.applySync(.init(events: [first, later, .settings(settings)]),
                                              guild: 1, channel: 2, message: 3, now: now).isEmpty)
            let saved = try await store.activityData(for: 1, includeDossiers: false, now: now)
            #expect(saved.tallies?["pets"] == [8: .init(total: reset ? 1 : 2, lastCountedAt: reset ? now - 10 : now)])
        }
    }

    @Test("A deleted tally's queued count stays deduplicated after recreation", arguments: [false, true])
    func countBeforeDeletion(addNewTally: Bool) async throws {
        try await withSync { sender in
            try await withSync { peer in
                try await sender.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: source)
                try await sender.deleteTally("js", for: 1)
                if addNewTally {
                    try await sender.createTally(.init(name: "new", words: [.init(text: "new")], reaction: "👀"), for: 1)
                    try await sender.recordMatch("new", for: 1, originalAuthorID: 8, at: now, messageID: source)
                }

                var message: UInt64 = 1
                while let batch = try await sender.nextSyncBatch(guild: 1, now: now) {
                    let post = try #require(SyncEnvelope.decode(batch.data, guild: 1))
                    await sender.acknowledgeSync(batch, message: message)
                    for store in [sender, peer] {
                        let invalid = try await store.applySync(post, guild: 1, channel: 2, message: message,
                                                                now: now, isSelf: store === sender)
                        #expect(invalid.isEmpty)
                    }
                    message += 1
                }
                try await sender.createTally(.init(name: "js", words: [.init(text: "js")], reaction: "👀"), for: 1)
                let recreated = SyncEnvelope(events: try await take(sender))
                let replay = SyncEnvelope(events: [.count(tally: "js", user: 8, message: source, at: now)])
                for store in [sender, peer] {
                    try await store.applySync(recreated, guild: 1, channel: 2, message: message, now: now, isSelf: store === sender)
                    try await store.applySync(replay, guild: 1, channel: 2, message: message + 1, now: now)
                    #expect(try await store.leaderboard("js", for: 1).entries.isEmpty)
                    if addNewTally { #expect(try await store.leaderboard("new", for: 1).entries.map(\.count) == [1]) }
                }
            }
        }
    }

    @Test("Deleting and recreating a tally in one flush cannot retain the peer's old counts")
    func recreate() async throws {
        try await withSync { store in
            try await store.deleteTally("js", for: 1)
            try await store.createTally(.init(name: "js", words: [.init(text: "js")], reaction: "👀"), for: 1)
            let events = try await take(store)
            try #require(events.count == 2)
            guard case .settings = events[0], case .counts("js", let counts) = events[1] else {
                Issue.record("Expected the recreated definition and its fresh counts"); return
            }
            #expect(counts.isEmpty)
        }
    }

    @Test("An expired original cannot receive local credit that all peers would drop")
    func localExpiry() async throws {
        try await withSync { store in
            let expired = SyncRoleProtocol.firstID(at: now - 14 * 86_400) - 1
            let count = try await store.recordMatch("js", for: 1, originalAuthorID: 8, at: now, messageID: expired)
            #expect(count.count == nil)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }

    @Test("A database larger than the portable data limit cannot be pushed in pieces")
    func oversizedPush() async throws {
        try await withSync { store in
            let day = try GuildStore.day(at: now)
            let totals = DossierTotals(messages: 1, interests: [String(repeating: "a", count: 1 << 22): 1])
            for user: UInt64 in [8, 9] {
                try await store.applySync(.init(events: [.dossier(user: user, enlisted: now, days: [day: totals])]),
                                          guild: 1, channel: 2, message: user, now: now)
            }
            let refusal = await #expect(throws: ActivityDataFile.Invalid.self) {
                try await store.syncPushData(guild: 1, now: now)
            }
            #expect(refusal?.description.hasPrefix("Data export exceeds 8 MiB") == true)
            #expect(try await store.nextSyncBatch(guild: 1, now: now) == nil)
        }
    }
}
