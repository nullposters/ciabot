import Foundation
import Testing
@testable import CIABotCore

@Suite struct ActivityDataStoreTests {
    struct Fixture: Decodable {
        let imports: [Row]
        struct Row: Decodable, CustomTestStringConvertible {
            let name: String
            var testDescription: String { name }
            let now: Double
            let before, file, want: ActivityFixtureValue
        }
    }

    private func jsonObject(_ raw: ActivityFixtureValue) throws -> [String: Any] {
        try #require(JSONSerialization.jsonObject(with: JSONEncoder().encode(raw)) as? [String: Any])
    }

    /// The fixture represents tallies by name. Only user and day ordering is insignificant.
    private func normalize(_ object: [String: Any]) -> NSDictionary {
        var object = object
        if let tallies = object["tallies"] as? [String: [[String: Any]]] {
            object["tallies"] = tallies.mapValues { $0.sorted { ($0["user"] as? String ?? "") < ($1["user"] as? String ?? "") } }
        }
        if let dossiers = object["dossiers"] as? [[String: Any]] {
            object["dossiers"] = dossiers.sorted { ($0["user"] as? String ?? "") < ($1["user"] as? String ?? "") }.map { person in
                var person = person
                if let days = person["days"] as? [[String: Any]] {
                    person["days"] = days.sorted { ($0["day"] as? Int ?? 0) < ($1["day"] as? Int ?? 0) }
                }
                return person
            }
        }
        object["ignored"] = (object["ignored"] as? [String])?.sorted()
        return object as NSDictionary
    }

    @Test(arguments: try SharedFixtures.load("data_file.json", as: Fixture.self).imports)
    func imports(_ row: Fixture.Row) async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let guild: UInt64 = 672
        let now = Date(timeIntervalSince1970: row.now)
        var before = try jsonObject(row.before)
        let counts = try #require(before["tallies"] as? [String: [[String: Any]]])
        before["ciabot_data"] = 1
        before["tallies"] = counts.map { ["name": $0.key, "counts": $0.value] as [String: Any] }
        let seed = try ActivityDataFile.decode(JSONSerialization.data(withJSONObject: before))
        let definitions = try TallyDefinitions(counts.keys.sorted().map {
            try TallyDefinition(name: $0, words: [MatchTerm(text: $0)], reaction: "👀")
        })
        let proposed = try ActivityDataFile.decode(JSONEncoder().encode(row.file))
        let actual = try await GuildStore.open(settings: db.settings)
        do {
            try await actual.observe(guild)
            try await actual.editConfiguration(for: guild, apply: true) { _, list in list = definitions }
            _ = try await actual.importActivity(seed, for: guild, now: now, apply: true)
            let snapshot = try await actual.activityData(for: guild, includeDossiers: true, now: now).encode()
            let preview = try await actual.importActivity(proposed, for: guild, now: now, apply: false)
            #expect(try await actual.activityData(for: guild, includeDossiers: true, now: now).encode() == snapshot, "\(row.name)")
            let result = try await actual.importActivity(proposed, for: guild, now: now, apply: true)
            #expect(result.changes == preview.changes, "\(row.name)")
            let second = try await actual.importActivity(proposed, for: guild, now: now, apply: true)
            #expect(!second.changed, "\(row.name)")
            let export = try await actual.activityData(for: guild, includeDossiers: true, now: now).encode()
            var output = try #require(JSONSerialization.jsonObject(with: export) as? [String: Any])
            let tables = try #require(output["tallies"] as? [[String: Any]])
            var mapped = [String: [[String: Any]]]()
            for table in tables {
                mapped[try #require(table["name"] as? String)] = try #require(table["counts"] as? [[String: Any]])
            }
            output.removeValue(forKey: "ciabot_data")
            #expect((output.removeValue(forKey: "raads") as? [[String: Any]])?.isEmpty == true)
            output["tallies"] = mapped
            output["skipped"] = result.skipped
            output["ignored"] = result.ignored
            #expect(normalize(output) == normalize(try jsonObject(row.want)), "\(row.name)")
            try await actual.close()
        } catch { try? await actual.close(); throw error }
    }
}

extension ActivityDataStoreTests {
    @Test func exactInterestNamesSurviveImportRestartAndExport() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let raw = #"""
        {"ciabot_data":1,"dossiers":[{"user":"8","enlisted":0,"days":[{"day":0,
        "totals":{"messages":12,"scored":12,"inter\u0065sts":{"café":3,"cafe\u0301":9,"~Y2Fmw6k=":1,"a\"b":2}}}]}]}
        """#
        let composed = "caf\u{e9}", decomposed = "cafe\u{301}"
        let input = try ActivityDataFile.decode(Data(raw.utf8))
        let now = Date(timeIntervalSince1970: 600)
        try await db.withStore { store in
            try await store.observe(11)
            let preview = try await store.importActivity(input, for: 11, now: now, apply: false)
            #expect(preview.changed)
            #expect(try await store.dossier(for: 11, user: 8, now: now) == nil)
            let saved = try await store.importActivity(input, for: 11, now: now, apply: true)
            #expect(saved.changes == preview.changes)
        }
        try await db.withStore { store in
            let file = try await store.activityData(for: 11, includeDossiers: true, now: now)
            let totals = try #require(file.dossiers?[8]?.days[0])
            #expect(totals.interests[composed] == 3 && totals.interests[decomposed] == 9)
            #expect(totals.interests["~Y2Fmw6k="] == 1 && totals.interests["a\"b"] == 2)
            let output = try file.encode()
            #expect(try ActivityDataFile.decode(output).dossiers == input.dossiers)
            let text = String(decoding: output, as: UTF8.self)
            #expect(text.utf8.contains(Array("\"\(composed)\":3".utf8)))
            #expect(text.utf8.contains(Array("\"\(decomposed)\":9".utf8)))
            let rendered = DossierRenderer.render(userID: 8, displayName: "test", daysEnlisted: 1, totals: totals,
                                                   interests: [composed, decomposed], state: .ready)
            #expect(rendered.utf8.contains(Array("\(decomposed) 75% · \(composed) 25%".utf8)))
            let unchanged = try await store.importActivity(input, for: 11, now: now, apply: true)
            #expect(!unchanged.changed)
        }
    }

    @Test func legacyInterestCountsAndExactNamesDuringScoring() throws {
        let prior = try JSONDecoder().decode(InterestCounts.self, from: Data(#"{"pets":3}"#.utf8))
        #expect(prior["pets"] == 3)
        let names = ["caf\u{e9}", "cafe\u{301}"]
        let model = TopicScoring(state: { .ready }, similarities: { _, examples in
            Array(repeating: 0.0, count: examples.count - 2) + [0.41, 0.95]
        })
        let result = DossierInterests.classify(TopicText("coffee shop"), custom: names, model: model)
        #expect(result.interest?.utf8.elementsEqual(names[1].utf8) == true)
    }

    @Test func fractionalTimesAndRollbackAfterPreview() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let raw = #"""
        {"ciabot_data":1,"pause":1700000000.125,
         "tallies":[{"name":"js","counts":[{"user":"5","count":27,"last":1699999999.25}]}],
         "dossiers":[{"user":"8","enlisted":1600000000.75,"days":[]}]}
        """#
        let input = try ActivityDataFile.decode(Data(raw.utf8))
        let now = Date(timeIntervalSince1970: 1_699_999_999)
        try await db.withStore { store in
            try await store.observe(11)
            let preview = try await store.importActivity(input, for: 11, now: now, apply: false)
            #expect(preview.changes.count == 3)
            try await store.recordMatch("js", for: 11, originalAuthorID: 5, at: now)
            // Dossier failure happens after both the pause change and the counts replacement.
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    CREATE TRIGGER fail_dossier BEFORE INSERT ON dossier_people
                    BEGIN SELECT RAISE(ABORT, 'test dossier failure'); END
                    """)
                await #expect(throws: (any Error).self) {
                    try await store.importActivity(input, for: 11, now: now, apply: true)
                }
                #expect(try await store.settings(for: 11).pausedUntil == nil)
                #expect(try await store.rankedCandidates("js", for: 11).entries.first?.count == 1)
                _ = try await sql.query("DROP TRIGGER fail_dossier")
            }
            try await store.recordMatch("js", for: 11, originalAuthorID: 6, at: now)
            let applied = try await store.importActivity(input, for: 11, now: now, apply: true)
            #expect(applied.changes.contains { $0.contains("2 stored, 1 in the file") })
        }
        try await db.withStore { store in
            let actual = try await store.activityData(for: 11, includeDossiers: true, now: now)
            #expect(actual.pause == input.pause && actual.dossiers == input.dossiers && actual.tallies == input.tallies)
            let expired = try await store.activityData(for: 11, includeDossiers: false, now: now.addingTimeInterval(2))
            #expect(expired.pause == .cleared && expired.dossiers == nil)
            #expect(try await store.settings(for: 11).pausedUntil?.timeIntervalSince1970 == 1_700_000_000.125)
            try await store.observe(12)
            #expect(try await store.enlistedCount(for: 12) == 0)
            #expect(try await store.rankedCandidates("js", for: 12).entries.isEmpty)
        }
    }
}

extension ActivityDataStoreTests {
    @Test func malformedStoredRowsAndCounterOverflow() async throws {
        let db = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: db.directory) }
        let now = Date(timeIntervalSince1970: 86_400)
        try await db.withStore { store in
            try await store.observe(2)
            try await store.updateSettings(for: 2) { $0.dossiersEnabled = true }
            let file = try ActivityDataFile.decode(Data(#"""
                {"ciabot_data":1,"dossiers":[{"user":"9","enlisted":100,"days":[{"day":1,
                "totals":{"messages":9223372036854775807}}]}]}
                """#.utf8))
            _ = try await store.importActivity(file, for: 2, now: now, apply: true)
            let token = try await #require(store.enlistment(for: 2, user: 9))
            await #expect(throws: GuildStore.StoreError.invalidStoredValue) {
                try await store.recordDossier(token, at: now, channel: 88, replyAuthor: nil, redacted: false,
                                              scored: false, interest: nil, eligible: { _ in true })
            }
            let saved = try await #require(store.dossier(for: 2, user: 9, now: now))
            #expect(saved.days[1]?.messages == Int.max && saved.days[1]?.channels.isEmpty == true)
            try await store.recordMatch("js", for: 2, originalAuthorID: 9, at: now)
            try await db.withSQL { sql in
                _ = try await sql.query("""
                    INSERT INTO tally_counts SELECT guild_id,tally_name,'009',total,last_counted_at FROM tally_counts
                    """)
                await #expect(throws: GuildStore.StoreError.invalidStoredValue) {
                    try await store.activityData(for: 2, includeDossiers: false, now: now)
                }
                _ = try await sql.query("UPDATE dossier_days SET totals = json_set(totals, '$.hours', json('[]'))")
                await #expect(throws: GuildStore.StoreError.invalidStoredValue) { try await store.dossier(for: 2, user: 9, now: now) }
            }
        }
    }
}
