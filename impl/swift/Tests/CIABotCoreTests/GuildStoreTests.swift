import Foundation
import SQLiteNIO
import Testing

@testable import CIABotCore

struct TemporaryGuildDatabase {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    let settings: StartupSettings
    var path: String { directory.appendingPathComponent("ciabot.db").path }

    init() throws {
        settings = try StartupSettings(environment: ["DISCORD_TOKEN": "dummy", "STATE_DIRECTORY": directory.path])
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    }

    func withStore(_ body: (GuildStore) async throws -> Void) async throws {
        let store = try await GuildStore.open(settings: settings)
        do {
            try await body(store)
        } catch {
            try? await store.close()
            throw error
        }
        try await store.close()
    }

    func withSQL(_ body: (SQLiteConnection) async throws -> Void) async throws {
        let connection = try await SQLiteConnection.open(storage: .file(path: path))
        do {
            try await body(connection)
        } catch {
            try? await connection.close()
            throw error
        }
        try await connection.close()
    }
}

@Test("First observation seeds each guild once and settings survive reopening the configured file")
private func observeAndReopenGuildStore() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    let guild = UInt64.max
    try await database.withStore { store in
        let fresh = try await store.observe(guild)
        #expect(fresh.embedsMode == .replace)
        #expect(fresh.words.isEmpty)
        #expect(fresh.reactions.isEmpty)
        #expect(try await store.tallies(for: guild).all.map(\.name) == ["js"])

        let previous = try await store.updateSettings(for: guild) { settings in
            let previous = settings.bypassPrefix
            settings.bypassPrefix = "!"
            settings.embedFixes = []
            settings.enabled = false
            return previous
        }
        #expect(previous == ">>")
        let other = try await store.observe(guild - 1)
        #expect(other.bypassPrefix == ">>")
        #expect(other.enabled)
        #expect(other.embedFixes == EmbedRules.defaults.all)
        #expect(try await store.tallies(for: guild - 1).all.map(\.name) == ["js"])
    }
    #expect(FileManager.default.fileExists(atPath: database.path))
    try await database.withStore { store in
        let reopened = try await store.observe(guild)
        #expect(reopened.bypassPrefix == "!")
        #expect(reopened.embedFixes.isEmpty)
        #expect(!reopened.enabled)
        #expect(try await store.tallies(for: guild).all.map(\.name) == ["js"])
        #expect(try await store.settings(for: guild - 1).bypassPrefix == ">>")
    }
}

@Test("Observing a preloaded guild with zero tally rows preserves its empty list")
private func preserveEmptyTallyList() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { _ in }
    var settings = GuildSettings.defaults
    settings.bypassPrefix = "old"
    let json = String(decoding: try JSONEncoder().encode(settings), as: UTF8.self)
    try await database.withSQL { connection in
        _ = try await connection.query("INSERT INTO guilds (id, settings) VALUES (?, ?)", [.text("71"), .text(json)])
    }
    try await database.withStore { store in
        let existing = try await store.observe(71)
        let tallies = try await store.tallies(for: 71)
        #expect(existing.bypassPrefix == "old")
        #expect(tallies.all.isEmpty)
    }
}

@Test("Invalid settings and throwing edits leave the saved guild intact")
private func rejectedGuildStoreEdits() async throws {
    enum Aborted: Error { case edit }
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        _ = try await store.observe(25)
        try await store.updateSettings(for: 25) { $0.styles = ["saved"] }
        let error = try await #require(throws: GuildSettings.ValidationError.self) {
            try await store.updateSettings(for: 25) { settings in
                settings.baseChance = 100
                settings.styles = []
                settings.enabled = false
            }
        }
        #expect(error.problems.count == 2)
        await #expect(throws: Aborted.edit) {
            try await store.updateSettings(for: 25) { settings in
                settings.styles = ["aborted"]
                throw Aborted.edit
            }
        }
    }
    try await database.withStore { store in
        let persisted = try await store.settings(for: 25)
        #expect(persisted.enabled)
        #expect(persisted.styles == ["saved"])
        #expect(persisted.baseChance == 20)
        #expect(try await store.tallies(for: 25).all.map(\.name) == ["js"])
    }
}

private func checkConcurrentEdits(first: GuildStore, second: GuildStore) async throws {
    async let observationA = first.observe(19)
    async let observationB = second.observe(19)
    _ = try await (observationA, observationB)
    let editIDs = Array(1...16)
    let savedSizes = try await withThrowingTaskGroup(of: Int.self) { group in
        for id in editIDs {
            let store = id.isMultiple(of: 2) ? first : second
            group.addTask {
                try await store.updateSettings(for: 19) { settings in
                    settings.channels.append(UInt64(id))
                    return settings.channels.count
                }
            }
        }
        var sizes: [Int] = []
        for try await size in group { sizes.append(size) }
        return sizes.sorted()
    }
    #expect(savedSizes == editIDs)
    let saved = try await first.settings(for: 19)
    #expect(saved.channels.sorted() == editIDs.map(UInt64.init))
    #expect(try await second.tallies(for: 19).all.map(\.name) == ["js"])
}

@Test("Simultaneous settings edits each see all earlier commits", arguments: [1, 2])
private func concurrentGuildStoreEdits(handleCount: Int) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { first in
        if handleCount == 1 {
            try await checkConcurrentEdits(first: first, second: first)
        } else {
            try await database.withStore { second in
                try await checkConcurrentEdits(first: first, second: second)
            }
        }
    }
}

@Test("A failed default tally insert rolls back first observation and the guild can be retried")
private func atomicFirstObservation() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { store in
        try await database.withSQL { connection in
            _ = try await connection.query("""
                CREATE TRIGGER reject_seed BEFORE INSERT ON tallies WHEN NEW.guild_id = '13'
                BEGIN SELECT RAISE(ABORT, 'test seed failure'); END
                """)
            await #expect(throws: (any Error).self) { try await store.observe(13) }
            let guilds = try await connection.query("SELECT id FROM guilds WHERE id = '13'")
            let tallies = try await connection.query("SELECT name FROM tallies WHERE guild_id = '13'")
            #expect(guilds.isEmpty)
            #expect(tallies.isEmpty)
            _ = try await connection.query("DROP TRIGGER reject_seed")
        }
        #expect(try await store.observe(13).enabled)
        #expect(try await store.tallies(for: 13).all.map(\.name) == ["js"])
    }
}

@Test("Cancelling an edit rolls back before either store starts another transaction")
private func cancelledGuildStoreEdit() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { first in
        let original = try await first.observe(25)
        try await database.withStore { second in
            let edit = Task {
                try await first.updateSettings(for: 25) { settings in
                    settings.enabled = false
                    withUnsafeCurrentTask { $0?.cancel() }
                    try Task.checkCancellation()
                }
            }
            await #expect(throws: CancellationError.self) { try await edit.value }

            await #expect(throws: Never.self) {
                try await second.updateSettings(for: 25) { settings in
                    #expect(settings.enabled == original.enabled)
                    settings.bypassPrefix = "!"
                }
            }
            let saved = try await first.settings(for: 25)
            #expect(saved.enabled == original.enabled)
            #expect(saved.bypassPrefix == "!")
        }
    }
}

@Test("A failed rollback retires its store and releases the database for another writer")
private func failedGuildStoreRollback() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { first in
        let original = try await first.observe(25)
        try await database.withStore { second in
            try await database.withSQL { connection in
                _ = try await connection.query("""
                    CREATE TRIGGER cancel_update BEFORE UPDATE ON guilds WHEN NEW.id = '25'
                    BEGIN SELECT RAISE(ROLLBACK, 'test forced rollback'); END
                    """)
            }
            let error = try await #require(throws: SQLiteError.self) {
                try await first.updateSettings(for: 25) { $0.enabled = false }
            }
            #expect(error.message == "test forced rollback")
            await #expect(throws: GuildStore.StoreError.closed) { try await first.settings(for: 25) }
            #expect(try await second.settings(for: 25).enabled == original.enabled)
            #expect(try await second.observe(26).enabled)
        }
    }
}

@Test private func guildStoreConfigurationImport() async throws {
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    let retained = try TallyDefinition(name: "js", words: [], reaction: "💡", topic: ["Swift language"], topicThreshold: 82)
    let added = try TallyDefinition(name: "food", words: [], reaction: "🥨", topic: ["Pretzels"])
    try await db.withStore { store in
        try await store.observe(12)
        try await store.recordMatch("js", for: 12, originalAuthorID: 2, at: Date())
        try await store.updateSettings(for: 12) { $0.pausedForever = true }
        let preview = try await store.editConfiguration(for: 12, apply: false) { settings, tallies in
            settings.enabled = false
            tallies = try TallyDefinitions([added, retained])
            return tallies.all.count
        }
        #expect(preview == 2)
        #expect(try await store.settings(for: 12).enabled)
        #expect(try await store.tallies(for: 12).all.map(\.name) == ["js"])
        try await store.updateSettings(for: 12) { $0.bypassPrefix = "x" }
        try await store.editConfiguration(for: 12, apply: true) { settings, tallies in
            settings.enabled = false
            settings.pausedForever = false
            tallies = try TallyDefinitions([added, retained])
        }
        #expect(try await store.settings(for: 12).bypassPrefix == "x")
        #expect(try await store.settings(for: 12).pausedForever)
        #expect(try await store.tallies(for: 12).all.map(\.name) == ["food", "js"])
        #expect(try await store.rankedCandidates("js", for: 12).entries.first?.count == 1)
    }
    try await db.withStore { store in
        let js = try await #require(store.tallies(for: 12).all.last)
        #expect(js.topic == retained.topic && js.topicThreshold == 82)
        try await db.withSQL { sql in
            _ = try await sql.query("CREATE TRIGGER fail_delete BEFORE DELETE ON tallies BEGIN SELECT RAISE(ABORT, 'fail'); END")
            await #expect(throws: (any Error).self) {
                try await store.editConfiguration(for: 12, apply: true) { settings, tallies in
                    settings.enabled = true
                    tallies = try TallyDefinitions([])
                }
            }
            #expect(try await !store.settings(for: 12).enabled)
            #expect(try await store.tallies(for: 12).all.count == 2)
            _ = try await sql.query("DROP TRIGGER fail_delete")
        }
        try await store.editConfiguration(for: 12, apply: true) { _, tallies in tallies = try TallyDefinitions([]) }
    }
    try await db.withStore { store in
        try await store.observe(12)
        #expect(try await store.tallies(for: 12).all.isEmpty)
    }
}

@Test private func guildStoreLegacyTopicAndDossierRows() async throws {
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    try await db.withStore { store in
        try await store.observe(333)
        try await store.recordMatch("js", for: 333, originalAuthorID: 3, at: Date())
    }
    try await db.withSQL { sql in
        _ = try await sql.query("UPDATE guilds SET settings = json_remove(settings, '$.dossiers_enabled', '$.dossier_interests')")
        _ = try await sql.query("UPDATE tallies SET definition = json_remove(definition, '$.topic', '$.topic_threshold')")
        _ = try await sql.query("ALTER TABLE tallies DROP COLUMN generation")
    }
    try await db.withStore { store in
        let old = try await store.observe(333)
        #expect(!old.dossiersEnabled && old.dossierInterests.isEmpty)
        let tally = try await #require(store.tallies(for: 333).all.first)
        #expect(!tally.words.isEmpty && tally.topic.isEmpty && tally.topicThreshold == 35)
        #expect(try await store.rankedCandidates("js", for: 333).entries.first?.count == 1)
        let snapshot = try await store.tallySnapshot(for: 333)
        let credit = try await store.recordMatch("js", for: 333, originalAuthorID: 3, at: Date(), matchedIn: snapshot)
        #expect(credit.count?.total == 2)
        try await store.updateSettings(for: 333) { $0.dossierInterests = ["Rain"] }
        await #expect(throws: GuildSettings.ValidationError.self) {
            try await store.updateSettings(for: 333) {
                $0.dossiersEnabled = true
                $0.dossierInterests = ["rain", "Rain"]
            }
        }
    }
    try await db.withStore { store in
        let saved = try await store.observe(333)
        #expect(!saved.dossiersEnabled && saved.dossierInterests == ["Rain"])
    }
    try await db.withSQL { sql in
        _ = try await sql.query("""
            UPDATE guilds SET settings = json_set(settings, '$.exclusions', json('[{"role":"333","features":["tallies"]}]'))
            """)
    }
    try await db.withStore { store in
        await #expect(throws: GuildSettings.ValidationError.self) { try await store.observe(333) }
    }
}

@Test("SQLite health probe opens the configured file read-only")
private func sqliteHealthProbe() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    let path = database.directory.appendingPathComponent("probe file #?.db").path
    let location = DatabaseLocation.sqlite(path: path)

    await #expect(throws: (any Error).self) { try await GuildStore.probe(location: location) }
    #expect(!FileManager.default.fileExists(atPath: path))

    let connection = try await SQLiteConnection.open(storage: .file(path: path))
    try await connection.close()
    await #expect(throws: (any Error).self) { try await GuildStore.probe(location: location) }
    let uninitialized = try await SQLiteConnection.open(storage: .file(path: path))
    let tables = try await uninitialized.query("SELECT name FROM sqlite_schema WHERE type = 'table'")
    try await uninitialized.close()
    #expect(tables.isEmpty)

    let store = try await GuildStore.open(location: location)
    try await store.close()
    try await GuildStore.probe(location: location)
}

@Test("SQLite health probes preserve file URI paths and force read-only access", arguments: [
    ("file:", ""),
    ("file:", "?mode=rw"),
    ("file://localhost", "?mo%64e=rwc&vfs=unix&cache=private#fragment?mode=rwc"),
    ("file://", "?unused=?mode=rw&mode=rw"),
])
private func sqliteHealthProbeURI(prefix: String, query: String) async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    let name = "probe file #?%25.db"
    let file = database.directory.appendingPathComponent(name)
    let uri = prefix + file.path(percentEncoded: true) + query
    let location = try DatabaseLocation(environment: ["CIABOT_DB": uri])

    await #expect(throws: (any Error).self) { try await GuildStore.probe(location: location) }
    #expect(try FileManager.default.contentsOfDirectory(atPath: database.directory.path).isEmpty)

    let store = try await GuildStore.open(location: .sqlite(path: file.path))
    _ = try await store.observe(25)
    try await store.close()
    try await GuildStore.probe(location: location)

    let readOnly = try await SQLiteStoreDatabase.openReadOnly(path: uri)
    let error = try await #require(throws: SQLiteError.self) {
        try await readOnly.query("DELETE FROM guilds")
    }
    try await readOnly.close()
    #expect(error.reason == .readOnly)
    #expect(try FileManager.default.contentsOfDirectory(atPath: database.directory.path) == [name])
}

@Test("SQLite health probes do not substitute a disk file for a memory URI")
private func sqliteHealthProbeMemory() async throws {
    let database = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: database.directory) }
    try await database.withStore { _ in }
    let uri = "file:\(database.directory.path(percentEncoded: true))/ciabot.db?%6Dode=mem%6Fry"
    let location = try DatabaseLocation(environment: ["CIABOT_DB": uri])

    await #expect(throws: (any Error).self) { try await GuildStore.probe(location: location) }
}
