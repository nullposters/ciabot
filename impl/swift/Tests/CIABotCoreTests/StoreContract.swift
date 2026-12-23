import Foundation
import Testing
@testable import CIABotCore

/// Give each scenario an isolated database. Every call to open must return a new handle
/// to that same database, including after all previous handles have closed.
struct StoreContract {
    let open: @Sendable () async throws -> GuildStore

    struct Scenario: Sendable, CustomTestStringConvertible {
        let testDescription: String
        let run: @Sendable (StoreContract) async throws -> Void

        init(_ name: String, _ run: @escaping @Sendable (StoreContract) async throws -> Void) {
            testDescription = name
            self.run = run
        }
    }

    static func scenarios() throws -> [Scenario] {
        let imports = try SharedFixtures.load("data_file.json", as: ActivityDataStoreTests.Fixture.self).imports
        let scores = try SharedFixtures.load("raads.json", as: RaadsDataFileFixtures.Fixture.self).dataFiles
        try #require(!imports.isEmpty && !scores.isEmpty)
        let storeScenarios = [
            Scenario("concurrent first observation and settings edits") { try await $0.concurrentEdits() },
            Scenario("rollback on edit failure or cancellation after a write") { try await $0.failedEdits() },
            Scenario("twelve simultaneous credits without cooldown") { try await $0.concurrentCredits(cooldown: 0) },
            Scenario("twelve simultaneous credits with cooldown") { try await $0.concurrentCredits(cooldown: 60) },
            Scenario("deleted and reordered tally generations survive reopening") { try await $0.tallyGenerations() },
            Scenario("replaced consent and the 90-day window") { try await $0.dossierConsent() },
            Scenario("numeric ranking, exclusions and guild isolation") { try await $0.rankings() },
            Scenario("export during a configuration change sees a complete snapshot") { try await $0.concurrentExport() },
            Scenario("multi-batch tally replacement persists every count") { try await $0.batchedTallyImport() },
            Scenario("multi-batch dossier and score import preserves omitted records") { try await $0.batchedDossierAndScoreImport() },
            Scenario("sync retry, displaced credits and snapshot edits across restart") { try await $0.syncRestart() },
            Scenario("only sync restores words when random_mode is omitted") { try await $0.syncRandomMode() },
            Scenario("sync applies a replacement across batches without losing a later credit") { try await $0.syncReplacement() },
            Scenario("queued and sent replacements survive earlier peer data") { try await $0.pendingReplacements() },
            Scenario("dossier records follow channel consent through restart") { try await $0.syncDossierConsent() },
            Scenario("dossier replacements preserve imported future days") { try await $0.syncFutureDossierDays() },
            Scenario("a pending enlistment preserves metadata over earlier dossier history") { try await $0.pendingEnlistment() },
            Scenario("a masked tally deletion clears counts and preserves a later reset") { try await $0.maskedTallyDeletion() },
            Scenario("masked credits cannot reappear after a reset") { try await $0.maskedCredit() },
        ]
        return try storeScenarios + imports.map(activityImport) + scores.map(scoreImport)
    }

    private let guild = UInt64.max
    private let now = Date(timeIntervalSince1970: 1_700_000_000.625)

    func withStore<T>(_ body: (GuildStore) async throws -> T) async throws -> T {
        let store = try await open()
        let result: T
        do { result = try await body(store) }
        catch {
            try? await store.close()
            throw error
        }
        try await store.close()
        return result
    }

    private func tally(_ name: String, cooldown: Int = 0) throws -> TallyDefinition {
        try TallyDefinition(name: name, words: [MatchTerm(text: name)], reaction: "👀", cooldownSeconds: cooldown)
    }

    private func syncRandomMode() async throws {
        try await withStore { store in
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.randomMode = .keywords }
            let omitted = "format = 1\nenabled = false\n"
            let file = try SettingsImport(Data(omitted.utf8))
            let inventory = GuildInventory(channels: [], roles: [], stickers: [])
            _ = try await file.process(store: store, guild: guild, inventory: inventory, apply: true)
            let imported = try await store.settings(for: guild)
            #expect(!imported.enabled && imported.randomMode == .keywords)

            try await store.startSync(guild: guild, channel: 3, startingAfter: 0)
            try await store.applySync(.init(events: [.settings(omitted)]), guild: guild, channel: 3, message: 1, now: now)
            #expect(try await store.settings(for: guild).randomMode == .words)
            try await store.applySync(.init(events: [.settings(omitted + "random_mode = 'keywords'")]),
                                      guild: guild, channel: 3, message: 2, now: now)
            #expect(try await store.settings(for: guild).randomMode == .keywords)
            try await store.applySync(.init(events: [.state(settings: omitted, data: .init())]),
                                      guild: guild, channel: 3, message: 3, now: now)
            #expect(try await store.settings(for: guild).randomMode == .words)
            #expect(try await store.nextSyncBatch(guild: guild, now: now) == nil)
        }
    }

    private func syncReplacement() async throws {
        try await withStore { store in
            let day = try GuildStore.day(at: now)
            let person = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 1)])
            let users = (1...602).map(UInt64.init)
            let data = ActivityDataFile(
                dossiers: Dictionary(uniqueKeysWithValues: users.map { ($0, person) }),
                raads: Dictionary(uniqueKeysWithValues: users.map { ($0, 42) })
            )
            try await store.observe(guild)
            _ = try await store.importActivity(data, for: guild, now: now, apply: true)
            try await store.observe(2)
            try await store.setRaadsScore(42, for: 2, user: 1)
            let settings = try await SettingsFile.export(store: store, guild: guild)
            try await store.startSync(guild: guild, channel: 3, startingAfter: 0, now: { now })
            let snapshot = ActivityDataFile(dossiers: [602: person], raads: [602: 0])
            try await store.applySync(.init(events: [.state(settings: String(decoding: settings, as: UTF8.self),
                                                           data: snapshot)]),
                                      guild: guild, channel: 3, message: 1, now: now)
            let saved = try await store.activityData(for: guild, includeDossiers: true, now: now)
            #expect(saved.raads == snapshot.raads)
            #expect(saved.dossiers == snapshot.dossiers)
            #expect(try await store.raadsScore(for: 2, user: 1) == 42)

            let source = SyncRoleProtocol.firstID(at: now)
            try await store.recordMatch("js", for: guild, originalAuthorID: 5, at: now, messageID: source)
            let batch = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            let receipt = try #require(SyncEnvelope.decode(batch.data, guild: guild))
            await store.acknowledgeSync(batch)
            // The channel placed a peer's deletion and recreation before our own count.
            try await store.applySync(.init(events: [
                .settings("format = 1\ntallies = []"), .settings(String(decoding: settings, as: UTF8.self))
            ]), guild: guild, channel: 3, message: 2, now: now)
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            for id: UInt64 in [3, 4] {
                try await store.applySync(receipt, guild: guild, channel: 3, message: id, now: now, isSelf: true)
            }
            #expect(try await store.leaderboard("js", for: guild).entries.first?.count == 1)
            #expect(try await store.nextSyncBatch(guild: guild, now: now) == nil)
        }
    }

    private func syncRestart() async throws {
        let channel: UInt64 = 2, user: UInt64 = 9
        let source = SyncRoleProtocol.firstID(at: now)
        let today = try GuildStore.day(at: now)
        let sent = try await withStore { store in
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await store.enlist(for: guild, user: user, at: now) { _ in true }
            let consent = try #require(try await store.enlistment(for: guild, user: user))
            try await store.startSync(guild: guild, channel: channel, startingAfter: 9, now: { now })
            try await store.recordMatch("js", for: guild, originalAuthorID: user, at: now, messageID: source)
            try await store.recordDossier(consent, at: now, channel: 7, replyAuthor: nil, redacted: true,
                                          scored: false, interest: nil, messageID: source) { _ in true }
            let batch = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            #expect(try await store.nextSyncBatch(guild: guild, now: now)?.data == batch.data)
            // A peer reset arrived before our post, whose HTTP response was lost.
            try await store.applySync(.init(events: [
                .counts(tally: "js", counts: [:]), .dossier(user: user, enlisted: now, days: [:]),
                .raads(user: user, score: 0)
            ]), guild: guild, channel: channel, message: 10, now: now)
            return try #require(SyncEnvelope.decode(batch.data, guild: guild))
        }
        try await withStore { store in
            #expect(try await store.startSync(guild: guild, channel: channel, startingAfter: 99, now: { now }) == 10)
            for id: UInt64 in [11, 11, 12] {
                try await store.applySync(sent, guild: guild, channel: channel, message: id, now: now, isSelf: true)
            }
            let push = try #require(try await store.syncPushData(guild: guild, now: now))
            let snapshot = try #require(SyncEnvelope.decode(push, guild: guild))
            // A local message and a command both land while the snapshot is in transit.
            let consent = try #require(try await store.enlistment(for: guild, user: user))
            try await store.recordMatch("js", for: guild, originalAuthorID: user, at: now, messageID: source + 1)
            try await store.recordDossier(consent, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source + 1) { _ in true }
            try await store.forgetRaadsScore(for: guild, user: user)
            // The snapshot must undo an intervening peer's credits. Our own queued deltas
            // follow the snapshot, while the pending score deletion must survive it.
            try await store.applySync(.init(events: [
                .count(tally: "js", user: user, message: source + 2, at: now),
                .record(user: user, message: source + 2, day: today, totals: .init(messages: 1, redactions: 1))
            ]), guild: guild, channel: channel, message: 13, now: now)
            try await store.applySync(snapshot, guild: guild, channel: channel, message: 14, now: now, isSelf: true)
            #expect(try await store.raadsScore(for: guild, user: user) == nil)
            let later = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            let changes = try #require(SyncEnvelope.decode(later.data, guild: guild))
            #expect(changes.events.count == 3)
            await store.acknowledgeSync(later)
            try await store.applySync(changes, guild: guild, channel: channel, message: .max, now: now, isSelf: true)
        }
        try await withStore { store in
            #expect(try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now }) == .max)
            try await store.applySync(.init(events: [.raads(user: user, score: 77)]),
                                      guild: guild, channel: channel, message: 100, now: now)
            let data = try await store.activityData(for: guild, includeDossiers: true, now: now)
            #expect(data.tallies?["js"]?[user]?.total == 2)
            #expect(data.dossiers?[user]?.days[today]?.messages == 2)
            #expect(data.dossiers?[user]?.days[today]?.redactions == 1)
            #expect(data.raads?.isEmpty == true)
            #expect(try await store.nextSyncBatch(guild: guild, now: now) == nil)
            try await store.pruneDossiers(now: now)
        }
    }

    private func pendingReplacements() async throws {
        try await withStore { store in
            let channel: UInt64 = 3, user: UInt64 = 9
            let day = try GuildStore.day(at: now)
            let source = SyncRoleProtocol.firstID(at: now)
            let person = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 1)])
            let counts: [UInt64: TallyCount] = [user: .init(total: 10, lastCountedAt: now)]
            let baseline = ActivityDataFile(tallies: ["js": counts], dossiers: [user: person], raads: [user: 77])
            try await store.observe(guild)
            _ = try await store.importActivity(baseline, for: guild, now: now, apply: true)
            let settings = try await SettingsFile.export(store: store, guild: guild)
            let document = String(decoding: settings, as: UTF8.self)
            try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            try await store.forget(for: guild, user: user)
            try await store.forgetRaadsScore(for: guild, user: user)
            try await store.resetTally("js", for: guild)
            try await store.updateSettings(for: guild) { $0.enabled = false }

            let credit = SyncEvent.count(tally: "js", user: user, message: source, at: now)
            try await store.applySync(.init(events: [
                .settings(document), .dossier(user: user, enlisted: now, days: person.days),
                .raads(user: user, score: 78), .counts(tally: "js", counts: counts), credit,
                .raads(user: 10, score: 42)
            ]), guild: guild, channel: channel, message: 1, now: now)
            #expect(try await store.raadsScore(for: guild, user: 10) == 42)
            #expect(try await store.dossier(for: guild, user: user, now: now) == nil)
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            let batch = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            let sent = try #require(SyncEnvelope.decode(batch.data, guild: guild))
            #expect(sent.events.contains { if case .dossier(user, nil, nil) = $0 { true } else { false } })
            #expect(sent.events.contains { if case .raads(user, nil) = $0 { true } else { false } })
            #expect(sent.events.contains { if case .counts("js", let counts) = $0 { counts.isEmpty } else { false } })
            await store.acknowledgeSync(batch, message: 3)

            try await store.applySync(.init(events: [.state(settings: document, data: baseline)]),
                                      guild: guild, channel: channel, message: 2, now: now)
            #expect(try await store.settings(for: guild).enabled == false)
            #expect(try await store.dossier(for: guild, user: user, now: now) == nil)
            #expect(try await store.raadsScore(for: guild, user: user) == nil)
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            #expect(try await store.raadsScore(for: guild, user: 10) == nil)

            try await store.applySync(sent, guild: guild, channel: channel, message: 3, now: now, isSelf: true)
            try await store.applySync(.init(events: [credit, .raads(user: user, score: 99)]),
                                      guild: guild, channel: channel, message: 4, now: now)
            #expect(try await store.raadsScore(for: guild, user: user) == 99)
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            #expect(try await store.settings(for: guild).enabled == false)
            #expect(try await store.nextSyncBatch(guild: guild, now: now) == nil)
        }
    }

    private func syncDossierConsent() async throws {
        let channel: UInt64 = 3, reEnlisted: UInt64 = 9, initial: UInt64 = 10, imported: UInt64 = 11
        let remote: UInt64 = 12
        let day = try GuildStore.day(at: now)
        let source = SyncRoleProtocol.firstID(at: now)
        let users = [reEnlisted, initial, imported]
        let records = users.map { SyncEvent.record(user: $0, message: source + $0, day: day, totals: .init(messages: 1)) }
        let sent = try await withStore { store in
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await store.enlist(for: guild, user: reEnlisted, at: now) { _ in true }
            try await store.enlist(for: guild, user: remote, at: now) { _ in true }
            try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            let old = try #require(try await store.enlistment(for: guild, user: remote))
            try #require(try await store.recordDossier(old, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                                      scored: false, interest: nil, messageID: source) { _ in true })
            try await store.applySync(.init(events: [
                .dossier(user: reEnlisted, enlisted: nil, days: nil), .dossier(user: remote, enlisted: nil, days: nil)
            ]), guild: guild, channel: channel, message: 1, now: now)
            try await store.enlist(for: guild, user: reEnlisted, at: now) { _ in true }
            try await store.enlist(for: guild, user: initial, at: now) { _ in true }
            _ = try await store.importActivity(.init(dossiers: [imported: .init(enlistedAt: now, days: [:])]),
                                               for: guild, now: now, apply: true)
            // The earlier record reaches us while these enrollments are still queued locally.
            try await store.applySync(.init(events: records), guild: guild, channel: channel, message: 2, now: now)
            for user in users {
                #expect(try await store.dossier(for: guild, user: user, now: now)?.days.isEmpty == true)
            }
            let batch = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            // Losing the upload response and reopening the store must preserve the distinction.
            return try #require(SyncEnvelope.decode(batch.data, guild: guild))
        }
        try await withStore { store in
            #expect(try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now }) == 2)
            try await store.applySync(.init(events: records), guild: guild, channel: channel, message: 3, now: now)
            for user in users {
                #expect(try await store.dossier(for: guild, user: user, now: now)?.days.isEmpty == true)
            }
            try await store.applySync(sent, guild: guild, channel: channel, message: 4, now: now, isSelf: true)
            // The deleted file's unsent source must remain deduplicated after restart.
            let replay: [SyncEvent] = [.dossier(user: remote, enlisted: now, days: nil),
                                       .record(user: remote, message: source, day: day, totals: .init(messages: 1))]
            for id: UInt64 in [5, 6] {
                try await store.applySync(.init(events: records + replay), guild: guild, channel: channel, message: id, now: now)
            }
            #expect(try await store.dossier(for: guild, user: remote, now: now)?.days.isEmpty == true)
            for user in users {
                #expect(try await store.dossier(for: guild, user: user, now: now)?.days[day]?.messages == 1)
            }
        }
    }

    private func syncFutureDossierDays() async throws {
        let channel: UInt64 = 3, user: UInt64 = 9, peerGuild: UInt64 = 2
        let day = try GuildStore.day(at: now)
        let tomorrow = Date(timeIntervalSince1970: Double(day + 1) * 86_400)
        let todayTotals = DossierTotals(messages: 4)
        let expected = DossierSnapshot(enlistedAt: now, days: [
            day: todayTotals, day + 1: .init(messages: 7, redactions: 2),
        ])
        let sent = try await withStore { sender in
            try await sender.observe(guild)
            try await sender.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            _ = try await sender.importActivity(.init(dossiers: [user: expected]), for: guild, now: now, apply: true)
            #expect(try await sender.dossier(for: guild, user: user, now: tomorrow) == expected)
            let exported = try await sender.activityData(for: guild, includeDossiers: true, now: now)
            #expect(exported.dossiers?[user]?.days == [day: todayTotals])

            let batch = try #require(try await sender.nextSyncBatch(guild: guild, now: now))
            let envelope = try #require(SyncEnvelope.decode(batch.data, guild: guild))
            await sender.acknowledgeSync(batch, message: 1)
            let invalid = try await sender.applySync(envelope, guild: guild, channel: channel, message: 1,
                                                     now: now, isSelf: true)
            #expect(invalid.isEmpty)
            #expect(try await sender.dossier(for: guild, user: user, now: tomorrow) == expected)
            #expect(try await sender.nextSyncBatch(guild: guild, now: tomorrow) == nil)
            return envelope
        }
        try await withStore { peer in
            // The peer uses an independent guild partition in the same test database.
            try await peer.observe(peerGuild)
            try await peer.startSync(guild: peerGuild, channel: channel, startingAfter: 0, now: { now })
            let invalid = try await peer.applySync(sent, guild: peerGuild, channel: channel, message: 1, now: now)
            #expect(invalid.isEmpty)
            #expect(try await peer.dossier(for: peerGuild, user: user, now: now)?.days == [day: todayTotals])
            #expect(try await peer.dossier(for: peerGuild, user: user, now: tomorrow) == expected)
            #expect(try await peer.nextSyncBatch(guild: peerGuild, now: tomorrow) == nil)
        }
    }

    private func pendingEnlistment() async throws {
        try await withStore { store in
            let channel: UInt64 = 3, primary: UInt64 = 9, omitted: UInt64 = 10, imported: UInt64 = 11, deleted: UInt64 = 12
            let day = try GuildStore.day(at: now)
            let source = SyncRoleProtocol.firstID(at: now)
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await store.enlist(for: guild, user: deleted, at: now) { _ in true }
            let settings = try await SettingsFile.export(store: store, guild: guild)
            try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            try await store.enlist(for: guild, user: primary, at: now) { _ in true }
            try await store.enlist(for: guild, user: omitted, at: now) { _ in true }
            try await store.forget(for: guild, user: deleted)
            let replacement = DossierSnapshot(enlistedAt: now, days: [day: .init(messages: 20)])
            _ = try await store.importActivity(.init(dossiers: [imported: replacement]), for: guild, now: now, apply: true)
            let token = try #require(try await store.enlistment(for: guild, user: primary))
            try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source) { _ in true }

            let earlier = now - 10
            let oldDays: [Int: DossierTotals] = [day: .init(messages: 5)]
            try await store.applySync(.init(events: [
                .dossier(user: primary, enlisted: earlier, days: oldDays),
                .dossier(user: omitted, enlisted: earlier, days: oldDays)
            ]), guild: guild, channel: channel, message: 1, now: now)
            #expect(try await store.enlistment(for: guild, user: primary) == token)
            #expect(try await store.dossier(for: guild, user: primary, now: now)?.days == oldDays)
            #expect(try await store.dossier(for: guild, user: omitted, now: now)?.days == oldDays)

            let person = DossierSnapshot(enlistedAt: earlier, days: [day: .init(messages: 8)])
            let data = ActivityDataFile(dossiers: [primary: person, imported: person, deleted: person])
            try await store.applySync(.init(events: [.state(settings: String(decoding: settings, as: UTF8.self), data: data)]),
                                      guild: guild, channel: channel, message: 2, now: now)
            #expect(try await store.enlistment(for: guild, user: primary) == token)
            #expect(try await store.dossier(for: guild, user: primary, now: now)?.days == person.days)
            #expect(try await store.dossier(for: guild, user: omitted, now: now)?.days == [:])
            #expect(try await store.dossier(for: guild, user: imported, now: now) == replacement)
            #expect(try await store.dossier(for: guild, user: deleted, now: now) == nil)

            var message: UInt64 = 3
            while let batch = try await store.nextSyncBatch(guild: guild, now: now) {
                let envelope = try #require(SyncEnvelope.decode(batch.data, guild: guild))
                await store.acknowledgeSync(batch, message: message)
                try await store.applySync(envelope, guild: guild, channel: channel, message: message, now: now, isSelf: true)
                message += 1
            }
            #expect(try await store.dossier(for: guild, user: primary, now: now)?.days[day]?.messages == 9)
        }
    }

    private func maskedTallyDeletion() async throws {
        try await withStore { store in
            let channel: UInt64 = 3, user: UInt64 = 9
            let source = SyncRoleProtocol.firstID(at: now)
            let tally = try self.tally("other")
            let counts: [UInt64: TallyCount] = [user: .init(total: 5, lastCountedAt: now)]
            try await store.observe(guild)
            try await store.createTally(tally, for: guild)
            try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            try await store.recordMatch("js", for: guild, originalAuthorID: user, at: now)
            try await store.recordMatch("js", for: guild, originalAuthorID: user, at: now, messageID: source)
            try await store.updateSettings(for: guild) { $0.enabled = false }
            _ = try await store.importActivity(.init(tallies: ["other": counts]), for: guild, now: now, apply: true)

            let deletedTallies = "format = 1\ntallies = []"
            try await store.applySync(.init(events: [.settings(deletedTallies)]),
                                      guild: guild, channel: channel, message: 1, now: now)
            #expect(try await store.tallies(for: guild).all.map(\.name) == ["js", "other"])
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            #expect(try await store.leaderboard("other", for: guild).entries.first?.count == 5)

            // The state cannot import counts for a tally absent from its settings.
            let snapshot = ActivityDataFile(tallies: ["js": counts, "other": [:]])
            try await store.applySync(.init(events: [.state(settings: deletedTallies, data: snapshot)]),
                                      guild: guild, channel: channel, message: 2, now: now)
            let invalid = try await store.applySync(.init(events: [
                .count(tally: "js", user: user, message: source + 1, at: now), .counts(tally: "js", counts: counts)
            ]), guild: guild, channel: channel, message: 3, now: now)
            #expect(invalid == [0, 1])
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            #expect(try await store.leaderboard("other", for: guild).entries.first?.count == 5)

            var message: UInt64 = 4
            while let batch = try await store.nextSyncBatch(guild: guild, now: now) {
                let envelope = try #require(SyncEnvelope.decode(batch.data, guild: guild))
                await store.acknowledgeSync(batch, message: message)
                try await store.applySync(envelope, guild: guild, channel: channel, message: message, now: now, isSelf: true)
                message += 1
            }
            #expect(try await store.settings(for: guild).enabled == false)
            #expect(try await store.leaderboard("js", for: guild).entries.first?.count == 1)
            #expect(try await store.leaderboard("other", for: guild).entries.first?.count == 5)
        }
    }

    private func maskedCredit() async throws {
        try await withStore { store in
            let channel: UInt64 = 3, user: UInt64 = 9
            let day = try GuildStore.day(at: now)
            let source = SyncRoleProtocol.firstID(at: now)
            try await store.observe(guild)
            try await store.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await store.enlist(for: guild, user: user, at: now) { _ in true }
            try await store.startSync(guild: guild, channel: channel, startingAfter: 0, now: { now })
            try await store.resetTally("js", for: guild)
            _ = try await store.importActivity(.init(dossiers: [user: .init(enlistedAt: now, days: [:])]),
                                               for: guild, now: now, apply: true)
            let first = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            let reset = try #require(SyncEnvelope.decode(first.data, guild: guild))
            let token = try #require(try await store.enlistment(for: guild, user: user))
            try await store.recordMatch("js", for: guild, originalAuthorID: user, at: now, messageID: source)
            try await store.recordDossier(token, at: now, channel: 7, replyAuthor: nil, redacted: false,
                                          scored: false, interest: nil, messageID: source) { _ in true }
            try await store.applySync(.init(events: [
                .count(tally: "js", user: user, message: source, at: now),
                .record(user: user, message: source, day: day, totals: .init(messages: 1))
            ]), guild: guild, channel: channel, message: 1, now: now)
            await store.acknowledgeSync(first, message: 2)
            try await store.applySync(reset, guild: guild, channel: channel, message: 2, now: now, isSelf: true)
            let second = try #require(try await store.nextSyncBatch(guild: guild, now: now))
            let credits = try #require(SyncEnvelope.decode(second.data, guild: guild))
            await store.acknowledgeSync(second, message: 3)
            try await store.applySync(credits, guild: guild, channel: channel, message: 3, now: now, isSelf: true)
            #expect(try await store.leaderboard("js", for: guild).entries.isEmpty)
            #expect(try await store.dossier(for: guild, user: user, now: now)?.days == [:])
        }
    }

    private func concurrentEdits() async throws {
        let channels = Array(UInt64(1)...16)
        try await withStore { first in
            try await withStore { second in
                async let a = first.observe(guild)
                async let b = second.observe(guild)
                let observations = try await [a, b]
                #expect(observations.allSatisfy { $0.channels.isEmpty && $0.enabled })
                #expect(try await second.tallies(for: guild).all.map(\.name) == ["js"])

                let sizes = try await withThrowingTaskGroup(of: Int.self) { group in
                    for channel in channels {
                        let writer = channel.isMultiple(of: 2) ? first : second
                        group.addTask {
                            try await writer.updateSettings(for: guild) { settings in
                                settings.channels.append(channel)
                                return settings.channels.count
                            }
                        }
                    }
                    var sizes = [Int]()
                    for try await size in group { sizes.append(size) }
                    return sizes.sorted()
                }
                #expect(sizes == Array(1...channels.count))
            }
        }
        try await withStore { reopened in
            let saved = try await reopened.settings(for: guild)
            let other = try await reopened.observe(guild - 1)
            #expect(saved.channels.sorted() == channels)
            #expect(other.channels.isEmpty)
        }
    }

    private func failedEdits() async throws {
        enum Aborted: Error { case edit }
        try await withStore { first in
            try await first.observe(guild)
            try await withStore { second in
                await #expect(throws: Aborted.edit) {
                    try await first.updateSettings(for: guild) {
                        $0.enabled = false
                        throw Aborted.edit
                    }
                }
                let edit = Task {
                    try await first.transaction {
                        var settings = try await first.requireSettings(for: guild)
                        settings.bypassPrefix = "cancelled"
                        try await first.saveSettings(settings, for: guild)
                        #expect(try await first.requireSettings(for: guild).bypassPrefix == "cancelled")
                        // Return normally so the transaction runner must detect cancellation before commit.
                        withUnsafeCurrentTask { $0?.cancel() }
                    }
                }
                await #expect(throws: CancellationError.self) { try await edit.value }
                try await second.updateSettings(for: guild) { settings in
                    #expect(settings.enabled)
                    #expect(settings.bypassPrefix == GuildSettings.defaults.bypassPrefix)
                    settings.bypassPrefix = "saved"
                }
                #expect(try await first.settings(for: guild).bypassPrefix == "saved")
            }
        }
    }

    private func concurrentCredits(cooldown: Int) async throws {
        let author = UInt64.max - 1
        let expected = cooldown == 0 ? Array(UInt64(1)...12) : [1]
        try await withStore { first in
            try await first.observe(guild)
            try await first.createTally(tally("coffee", cooldown: cooldown), for: guild)
            try await withStore { second in
                let totals = try await withThrowingTaskGroup(of: UInt64?.self) { group in
                    for index in 0..<12 {
                        let writer = index.isMultiple(of: 2) ? first : second
                        group.addTask {
                            let match = try await writer.recordMatch("coffee", for: guild, originalAuthorID: author, at: now)
                            #expect(match.reaction.reactions == ["👀"])
                            return match.count?.total
                        }
                    }
                    var totals = [UInt64]()
                    for try await total in group {
                        if let total { totals.append(total) }
                    }
                    return totals.sorted()
                }
                #expect(totals == expected)
            }
        }
        try await withStore { reopened in
            let counts = try await reopened.activityData(for: guild, includeDossiers: false, now: now).tallies
            #expect(counts?["coffee"] == [author: TallyCount(total: UInt64(expected.count), lastCountedAt: now)])
        }
    }

    private func tallyGenerations() async throws {
        let old = try await withStore { first in
            try await first.observe(guild)
            for name in ["keep", "other"] { try await first.createTally(tally(name), for: guild) }
            let snapshot = try await first.tallySnapshot(for: guild)
            try await first.recordMatch("js", for: guild, originalAuthorID: 1, at: now)
            try await first.recordMatch("keep", for: guild, originalAuthorID: 1, at: now)
            try await withStore { second in
                try await second.deleteTally("js", for: guild)
                try await second.editConfiguration(for: guild, apply: true) { _, tallies in
                    tallies = try TallyDefinitions(tallies.all.reversed())
                }
            }
            return snapshot
        }
        try await withStore { reopened in
            try await reopened.observe(guild)
            #expect(try await reopened.tallies(for: guild).all.map(\.name) == ["other", "keep"])
            let retained = try await reopened.recordMatch("keep", for: guild, originalAuthorID: 1, at: now, matchedIn: old)
            #expect(retained.count?.total == 2)
            try await reopened.createTally(tally("js"), for: guild)
            await #expect(throws: GuildStore.StoreError.unknownTally("js")) {
                try await reopened.recordMatch("js", for: guild, originalAuthorID: 1, at: now, matchedIn: old)
            }
            #expect(try await reopened.leaderboard("js", for: guild).entries.isEmpty)
        }
    }

    private func record(_ token: DossierEnlistment, in store: GuildStore, at date: Date) async throws -> Bool {
        try await store.recordDossier(token, at: date, channel: 4, replyAuthor: nil, redacted: false,
                                      scored: true, interest: "coffee", eligible: { _ in true })
    }

    private func dossierConsent() async throws {
        let today = 20_000
        let firstDay = Date(timeIntervalSince1970: Double((today - 90) * 86_400) + 0.25)
        let lastDay = firstDay.addingTimeInterval(90 * 86_400)
        let stale = try await withStore { first in
            try await first.observe(guild)
            try await first.updateSettings(for: guild) { $0.dossiersEnabled = true }
            try await first.enlist(for: guild, user: 2, at: firstDay, eligible: { _ in true })
            let token = try await #require(first.enlistment(for: guild, user: 2))
            #expect(try await record(token, in: first, at: firstDay))
            try await withStore { second in
                let forgotten = try await second.forget(for: guild, user: 2)
                let enlisted = try await second.enlist(for: guild, user: 2, at: firstDay, eligible: { _ in true })
                #expect(forgotten && enlisted)
            }
            #expect(try await !record(token, in: first, at: firstDay))
            let reenlisted = try await #require(first.enlistment(for: guild, user: 2))
            #expect(try await record(reenlisted, in: first, at: firstDay))
            // Replacing a dossier at the same enlistment time must also invalidate queued writes.
            let replacement = ActivityDataFile(dossiers: [2: DossierSnapshot(enlistedAt: firstDay, days: [:])])
            let result = try await first.importActivity(replacement, for: guild, now: firstDay, apply: true)
            #expect(result.changed)
            return reenlisted
        }
        try await withStore { reopened in
            let current = try await #require(reopened.enlistment(for: guild, user: 2))
            #expect(current != stale && current.enlistedAt == firstDay)
            #expect(try await !record(stale, in: reopened, at: lastDay))
            let empty = try await #require(reopened.dossier(for: guild, user: 2, now: firstDay))
            #expect(empty.days.isEmpty)
            for day in [firstDay, firstDay.addingTimeInterval(86_400), lastDay] {
                #expect(try await record(current, in: reopened, at: day))
            }
            try await reopened.updateSettings(for: guild) { $0.dossiersEnabled = false }
            try await reopened.pruneDossiers(now: lastDay)
            // Reading as of day 90 ago distinguishes physical pruning from a read-time window.
            let old = try await #require(reopened.dossier(for: guild, user: 2, now: firstDay))
            #expect(old.days.isEmpty)
            let kept = try await #require(reopened.dossier(for: guild, user: 2, now: lastDay))
            #expect(kept.days.keys.sorted() == [today - 89, today])
            #expect(kept.days[today - 89]?.interests == ["coffee": 1])
        }
    }

    private func rankings() async throws {
        let other = guild - 1
        let userIDs: [UInt64] = [.max, 10, 2]
        try await withStore { store in
            // A score can be saved before the first guild observation.
            for id in userIDs { try await store.setRaadsScore(0, for: guild, user: id) }
            try await store.setRaadsScore(240, for: other, user: 2)
            try await store.observe(guild)
            try await store.observe(other)
            for id in userIDs {
                try await store.recordMatch("js", for: guild, originalAuthorID: id, at: now)
            }
            try await store.recordMatch("js", for: guild, originalAuthorID: 99, at: now.addingTimeInterval(-0.125))
            try await store.recordMatch("js", for: other, originalAuthorID: 2, at: now)
            try await store.updateSettings(for: guild) {
                $0.exclusions = [Exclusion(target: .user(10), features: [.tallies])]
            }
        }
        try await withStore { reopened in
            let scores = try await reopened.raadsLeaderboard(for: guild)
            #expect(scores.map(\.user) == [2, 10, .max])
            #expect(scores.map(\.score) == [0, 0, 0])
            #expect(try await reopened.forgetRaadsScore(for: guild, user: 2))
            #expect(try await reopened.raadsScore(for: guild, user: 2) == nil)
            #expect(try await reopened.raadsScore(for: other, user: 2) == 240)
            let settings = try await reopened.settings(for: guild)
            #expect(settings.excludedFeatures(author: 10, roles: []) == [.tallies])
            let ranked = try await reopened.rankedCandidates("js", for: guild, excluding: [10])
            #expect(ranked.entries.map(\.userID) == [99, 2, .max])
            #expect(try await reopened.leaderboard("js", for: guild).entries.map(\.userID) == [99, 2, 10, .max])
            #expect(try await reopened.leaderboard("js", for: other).entries.map(\.userID) == [2])
        }
    }

    private func concurrentExport() async throws {
        try await withStore { reader in
            try await reader.observe(guild)
            try await reader.recordMatch("js", for: guild, originalAuthorID: 2, at: now)
            try await withStore { writer in
                let next = try TallyDefinitions([tally("coffee")])
                async let change: Void = writer.editConfiguration(for: guild, apply: true) { settings, tallies in
                    settings.enabled = false
                    tallies = next
                }
                let snapshot = try await reader.activitySnapshot(for: guild, includeDossiers: true, now: now)
                try await change
                let names = snapshot.tallies.all.map(\.name)
                if snapshot.settings.enabled {
                    #expect(names == ["js"])
                    #expect(snapshot.data.tallies == ["js": [2: TallyCount(total: 1, lastCountedAt: now)]])
                } else {
                    #expect(names == ["coffee"])
                    #expect(snapshot.data.tallies == ["coffee": [:]])
                }
            }
        }
    }
}

private extension StoreContract {
    func batchedTallyImport() async throws {
        let counts = Dictionary(uniqueKeysWithValues: (1...1_000).map { index in
            let user = index == 1_000 ? UInt64.max : UInt64(index)
            let total = index == 1_000 ? UInt64.max : UInt64(index * 2)
            let timestamp = now.addingTimeInterval(-Double(index) / 8)
            return (user, TallyCount(total: total, lastCountedAt: timestamp))
        })
        let obsolete = TallyCount(total: 10, lastCountedAt: now)
        let baseline = ActivityDataFile(pause: .cleared, tallies: ["js": [1: obsolete, guild - 1: obsolete]],
                                        dossiers: [:], raads: [:])
        let expected = ActivityDataFile(pause: .cleared, tallies: ["js": counts], dossiers: [:], raads: [:])
        let replacement = ActivityDataFile(tallies: ["js": counts])
        try await verifyImport(ActivityDataFile.decode(replacement.encode()), at: now, before: baseline,
                               want: expected, skipped: [], ignored: [])
    }

    func batchedDossierAndScoreImport() async throws {
        let day = try GuildStore.day(at: now)
        let enlistedAt = now.addingTimeInterval(-90 * 86_400)
        let omitted = UInt64.max - 1
        let users = Array(UInt64(1)...605) + [.max]
        let empty = DossierSnapshot(enlistedAt: enlistedAt, days: [:])
        let old = DossierSnapshot(enlistedAt: enlistedAt, days: [day - 1: .init(messages: 4)])
        let dossiers = Dictionary(uniqueKeysWithValues: users.map { user in
            let person = user == 2 ? empty : DossierSnapshot(enlistedAt: enlistedAt, days: [
                day - 89: .init(messages: 3, channels: [String(UInt64.max): 3]),
                day: .init(messages: Int(user % 7) + 1, interests: ["coffee": 1]),
            ])
            return (user, person)
        })
        let first = try #require(dossiers[1])
        var importedDossiers = dossiers
        importedDossiers[1] = DossierSnapshot(enlistedAt: enlistedAt, days:
            first.days.merging([day - 90: .init(messages: 9)], uniquingKeysWith: { first, _ in first }))
        let scores = Dictionary(uniqueKeysWithValues: users.map { ($0, Int($0 % 241)) })
        let baseline = ActivityDataFile(pause: .cleared, tallies: ["js": [:]], dossiers: [
            1: old, 2: empty, omitted: old,
        ], raads: [1: 80, 2: 2, omitted: 240])
        let expected = ActivityDataFile(pause: .cleared, tallies: ["js": [:]],
                                        dossiers: dossiers.merging([omitted: old], uniquingKeysWith: { first, _ in first }),
                                        raads: scores.merging([omitted: 240], uniquingKeysWith: { first, _ in first }))
        let replacement = ActivityDataFile(dossiers: importedDossiers, raads: scores)
        try await verifyImport(ActivityDataFile.decode(replacement.encode()), at: now, before: baseline,
                               want: expected, skipped: [], ignored: [])
    }

    // The fixture indexes tallies by name, while a portable activity file lists name/count pairs.
    struct ImportState: Decodable {
        let tallies: [String: ActivityFixtureValue]
        let dossiers, pause: ActivityFixtureValue?
        let skipped, ignored: [String]?

        func document() throws -> ActivityDataFile {
            let portable = ActivityFixtureValue.object([
                "ciabot_data": .integer(1),
                "tallies": .array(tallies.map { .object(["name": .text($0.key), "counts": $0.value]) }),
                "dossiers": dossiers ?? .array([]),
                "raads": .array([]),
                "pause": pause ?? .null,
            ])
            return try ActivityDataFile.decode(JSONEncoder().encode(portable))
        }
    }

    static func activityImport(_ row: ActivityDataStoreTests.Fixture.Row) throws -> Scenario {
        let decoder = JSONDecoder()
        let before = try decoder.decode(ImportState.self, from: JSONEncoder().encode(row.before))
        let want = try decoder.decode(ImportState.self, from: JSONEncoder().encode(row.want))
        let file = try ActivityDataFile.decode(JSONEncoder().encode(row.file))
        let seed = try before.document(), expected = try want.document()
        let skipped = try #require(want.skipped), ignored = try #require(want.ignored)
        let date = Date(timeIntervalSince1970: row.now)
        return Scenario("data_file.json · \(row.name)") { contract in
            try await contract.verifyImport(file, at: date, before: seed, want: expected, skipped: skipped, ignored: ignored)
        }
    }

    static func scoreImport(_ row: RaadsDataFileFixtures.Fixture.Row) throws -> Scenario {
        let name = "raads.json · \(row.name)"
        let bytes = try JSONEncoder().encode(row.file)
        if row.invalid == true {
            return Scenario(name) { _ in
                #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(bytes) }
            }
        }
        func state(_ scores: [String: Int]) throws -> ActivityDataFile {
            var scoresByID = [UInt64: Int]()
            for (user, score) in scores { scoresByID[try #require(UInt64(user))] = score }
            return ActivityDataFile(pause: .cleared, tallies: ["js": [:]], dossiers: [:], raads: scoresByID)
        }
        let seed = try state(row.before ?? [:]), expected = try state(#require(row.want))
        let file = try ActivityDataFile.decode(bytes), ignored = row.ignored ?? []
        return Scenario(name) { contract in
            try await contract.verifyImport(file, at: contract.now, before: seed, want: expected, skipped: [], ignored: ignored)
        }
    }

    func verifyImport(_ file: ActivityDataFile, at date: Date, before: ActivityDataFile,
                      want: ActivityDataFile, skipped: [String], ignored: [String]) async throws {
        let definitions = try TallyDefinitions(#require(before.tallies).keys.sorted().map { try tally($0) })
        let expected = try want.encode()
        let seed = try before.encode()
        func exported(_ store: GuildStore) async throws -> Data {
            try await store.activityData(for: guild, includeDossiers: true, now: date).encode()
        }

        try await withStore { store in
            try await store.observe(guild)
            try await store.editConfiguration(for: guild, apply: true) { _, tallies in tallies = definitions }
            _ = try await store.importActivity(before, for: guild, now: date, apply: true)
            let preview = try await store.importActivity(file, for: guild, now: date, apply: false)
            #expect(try await exported(store) == seed)
            #expect(preview.changed == (seed != expected))
            let applied = try await store.importActivity(file, for: guild, now: date, apply: true)
            #expect(applied.changes == preview.changes)
            #expect(try await exported(store) == expected)
            let repeated = try await store.importActivity(file, for: guild, now: date, apply: true)
            #expect(!repeated.changed)
            for result in [preview, applied, repeated] {
                #expect(result.skipped == skipped)
                #expect(result.ignored.sorted() == ignored.sorted())
            }
        }
        try await withStore { reopened in
            let persisted = try await exported(reopened)
            #expect(persisted == expected)
        }
    }
}
