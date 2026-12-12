import Foundation
import Testing
@testable import CIABotCore

private struct ExclusionFixture: Decodable {
    let cases: [Resolution]
    let valid, invalid: [Validation]
    struct Resolution: Decodable {
        let name, author: String
        let roles: [String]
        let want: Set<ExclusionFeature>
        let exclusions: [Exclusion]
    }
    struct Validation: Decodable {
        let name: String
        let exclusions: [[String: Field]]
        enum Field: Codable {
            case text(String), features([String])
            init(from decoder: Decoder) throws {
                let field = try decoder.singleValueContainer()
                if let value = try? field.decode(String.self) { self = .text(value) }
                else { self = .features(try field.decode([String].self)) }
            }
            func encode(to encoder: Encoder) throws {
                var field = encoder.singleValueContainer()
                switch self {
                case .text(let text): try field.encode(text)
                case .features(let features): try field.encode(features)
                }
            }
        }
    }
}
@Test(arguments: try SharedFixtures.load("exclusions.json", as: ExclusionFixture.self).cases)
private func sharedExclusionResolution(_ row: ExclusionFixture.Resolution) throws {
    var settings = GuildSettings.defaults
    settings.exclusions = row.exclusions
    try settings.validate(guildID: 999)
    let features = settings.excludedFeatures(author: try #require(UInt64(row.author)), roles: Set(row.roles.compactMap(UInt64.init)))
    #expect(features == row.want, "\(row.name)")
}

@Test private func sharedExclusionValidation() throws {
    let fixture = try SharedFixtures.load("exclusions.json", as: ExclusionFixture.self)
    for (rows, valid) in [(fixture.valid, true), (fixture.invalid, false)] {
        for row in rows {
            let bytes = try JSONEncoder().encode(row.exclusions)
            func validate() throws {
                var settings = GuildSettings.defaults
                settings.exclusions = try JSONDecoder().decode([Exclusion].self, from: bytes)
                try settings.validate(guildID: 999)
            }
            if valid { #expect(throws: Never.self, "\(row.name)") { try validate() } }
            else { #expect(throws: (any Error).self, "\(row.name)") { try validate() } }
        }
    }
}

@Test private func exclusionPolicyBoundsAndMigration() async throws {
    let db = try TemporaryGuildDatabase()
    defer { try? FileManager.default.removeItem(at: db.directory) }
    try await db.withStore { store in
        try await store.observe(999)
        try await store.recordMatch("js", for: 999, originalAuthorID: 4, at: Date())
    }
    try await db.withSQL { connection in
        _ = try await connection.query("""
            UPDATE guilds SET settings = json_remove(settings, '$.channels_cover', '$.exclusions',
                '$.reactions_enabled', '$.tallies_enabled') WHERE id = '999'
            """)
    }
    let entries = (1...500).map { Exclusion(target: .role(UInt64($0)), features: [.redaction]) }
    try await db.withStore { store in
        let legacy = try await store.observe(999)
        #expect(legacy.channelsCover == .redaction && legacy.reactionsEnabled && legacy.talliesEnabled && legacy.exclusions.isEmpty)
        try await store.updateSettings(for: 999) {
            $0.exclusions = entries
            $0.channelsCover = .everything
            $0.reactionsEnabled = false
            $0.talliesEnabled = false
        }
        await #expect(throws: GuildSettings.ValidationError.self) {
            try await store.updateSettings(for: 999) { $0.exclusions.append(.init(target: .user(1), features: [.embeds])) }
        }
        for target: ExclusionTarget in [.user(999), .role(999)] {
            await #expect(throws: GuildSettings.ValidationError.self) {
                try await store.updateSettings(for: 999) { $0.exclusions = [.init(target: target, features: [.dossiers])] }
            }
        }
    }
    try await db.withStore { store in
        let saved = try await store.settings(for: 999)
        #expect(saved.exclusions == entries && saved.channelsCover == .everything && !saved.reactionsEnabled && !saved.talliesEnabled)
        #expect(try await store.rankedCandidates("js", for: 999).entries.map(\.userID) == [4])
        #expect(saved.embedFixes == EmbedRules.defaults.all)
    }
}
