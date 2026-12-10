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

    private static let directory = URL(fileURLWithPath: #filePath)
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
