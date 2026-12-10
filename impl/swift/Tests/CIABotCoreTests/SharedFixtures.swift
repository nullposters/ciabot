import Foundation

enum SharedFixtures {
    private struct Header: Decodable {
        let version: Int
    }

    private struct Cases<Case: Decodable>: Decodable {
        let cases: [Case]
    }

    private enum FixtureError: Error, CustomStringConvertible {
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

    static func load<Fixture: Decodable>(_ file: String, as type: Fixture.Type) throws -> Fixture {
        let directory = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .appendingPathComponent("../../../../spec/cases", isDirectory: true)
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
