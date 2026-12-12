import Foundation
import Testing
@testable import CIABotCore

private struct ExclusionFixture: Decodable {
    let cases: [Resolution]
    let valid, invalid: [Validation]
    struct Resolution: Decodable, CustomTestStringConvertible {
        let name, author: String
        var testDescription: String { name }
        let roles: [String]
        let want: Set<ExclusionFeature>
        let exclusions: [Exclusion]
    }
    struct Validation: Decodable, CustomTestStringConvertible {
        let name: String
        var testDescription: String { name }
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

private func validateFixture(_ row: ExclusionFixture.Validation) throws {
    var settings = GuildSettings.defaults
    settings.exclusions = try JSONDecoder().decode([Exclusion].self, from: JSONEncoder().encode(row.exclusions))
    try settings.validate(guildID: 999)
}

@Test(arguments: try SharedFixtures.load("exclusions.json", as: ExclusionFixture.self).valid)
private func sharedExclusionValid(_ row: ExclusionFixture.Validation) throws {
    try validateFixture(row)
}

@Test(arguments: try SharedFixtures.load("exclusions.json", as: ExclusionFixture.self).invalid)
private func sharedExclusionInvalid(_ row: ExclusionFixture.Validation) {
    #expect(throws: (any Error).self) { try validateFixture(row) }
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
