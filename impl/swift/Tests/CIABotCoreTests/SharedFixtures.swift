import Foundation
import Testing

enum SharedFixtures {
    private struct Header: Decodable {
        let version: Int
    }

    private struct Cases<Case: Decodable>: Decodable {
        let cases: [Case]
    }

    fileprivate enum FixtureError: Error, Equatable, CustomStringConvertible {
        case unsupportedVersion(String, Int)
        case emptyCases(String)

        var description: String {
            switch self {
            case let .unsupportedVersion(file, version):
                "\(file) uses unsupported fixture version \(version)"
            case let .emptyCases(file):
                "\(file) has no fixture cases"
            }
        }
    }

    fileprivate static let directory = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent()
        .appendingPathComponent("../../../../spec/cases", isDirectory: true)

    static func load<Fixture: Decodable>(
        _ file: String,
        as type: Fixture.Type,
        in directory: URL = directory
    ) throws -> Fixture {
        let data = try Data(contentsOf: directory.appendingPathComponent(file))
        let decoder = JSONDecoder()
        let header = try decoder.decode(Header.self, from: data)
        guard header.version == 1 else {
            throw FixtureError.unsupportedVersion(file, header.version)
        }
        return try decoder.decode(type, from: data)
    }

    static func cases<Case: Decodable>(_ file: String, as type: Case.Type) throws -> [Case] {
        let fixture = try load(file, as: Cases<Case>.self)
        guard !fixture.cases.isEmpty else {
            throw FixtureError.emptyCases(file)
        }
        return fixture.cases
    }
}

@Test("Every shared fixture section has a Swift runner or an explicit coverage gap")
private func sharedFixtureCatalog() throws {
    let covered: [String: Set<String>] = [
        "bulk_words.json": ["max_words", "cases"],
        "exclusions.json": ["cases", "valid", "invalid"],
        "random_redact.json": ["default_chances", "cases"],
        "settings_file.json": ["cases"],
        "data_file.json": ["imports", "invalid"],
        "dossiers.json": ["built_in_interests", "files", "closest", "invalid_interests", "valid_interests"],
        "topics.json": ["stopwords", "default_threshold", "plain_text", "candidates", "keyword_redact",
                        "counting", "invalid_tallies", "valid_tallies", "settings_files"],
        "embed.json": ["default_rules", "cases", "sites", "hosts"],
        "embed_replace.json": ["cases", "tracking"],
        "fake_query.json": ["cases"],
        "match.json": ["cases"],
        "reactions.json": ["cases", "invalid"],
        "redact.json": ["default_chances", "default_styles", "chances", "cases"],
        "replay.json": ["max_length", "cases"],
        "tally.json": ["default_tallies", "counting", "reactions"],
        "url.json": ["cases"],
        "raads.json": ["cases", "links", "data_files"],
    ]
    let deferred: [String: Set<String>] = [
        // Swift's dossier settings files still need the shared examples, reactions and channel cases.
        "dossiers.json": ["settings_files"],
        // Startup role announcements use roles-v1.json. The state sync and message election cases are separate.
        "sync.json": ["cases", "acting"],
    ]
    let cataloguedFiles = Set(covered.keys).union(deferred.keys)
    let files = try FileManager.default.contentsOfDirectory(at: SharedFixtures.directory, includingPropertiesForKeys: nil)
        .filter { $0.pathExtension == "json" }
    #expect(Set(files.map(\.lastPathComponent)) == cataloguedFiles)
    for file in files {
        let name = file.lastPathComponent
        let coveredSections = covered[name, default: []]
        let deferredSections = deferred[name, default: []]
        #expect(coveredSections.isDisjoint(with: deferredSections), "Covered section still marked deferred in \(name)")
        let document = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
        let fields = try #require(document as? [String: Any])
        #expect(fields["version"] as? Int == 1, "Unsupported fixture version in \(name)")
        #expect(Set(fields.keys).subtracting(["version"]) == coveredSections.union(deferredSections),
                "Uncatalogued or missing section in \(name)")
    }
}

@Test("Shared fixture loading rejects missing, malformed and unsupported input")
private func invalidFixtures() throws {
    let files = FileManager.default
    let directory = files.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
    try files.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? files.removeItem(at: directory) }

    let file = "fixture.json"
    let url = directory.appendingPathComponent(file)
    let type = [String: Int].self
    #expect(throws: CocoaError.self) {
        try SharedFixtures.load(file, as: type, in: directory)
    }

    try Data("{".utf8).write(to: url)
    #expect(throws: DecodingError.self) {
        try SharedFixtures.load(file, as: type, in: directory)
    }

    try Data(#"{"version":2}"#.utf8).write(to: url)
    #expect(throws: SharedFixtures.FixtureError.unsupportedVersion(file, 2)) {
        try SharedFixtures.load(file, as: type, in: directory)
    }
}
