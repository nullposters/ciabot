import Foundation
import Testing

@testable import CIABotCore

private struct URLCase: Decodable, Sendable, CustomTestStringConvertible {
    let name: String
    let text: String
    let want: Bool

    var testDescription: String { name }
}

private struct URLCases: Decodable {
    let version: Int
    let cases: [URLCase]

    static func load() throws -> [URLCase] {
        let casesURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .appendingPathComponent("../../../../spec/cases/url.json")
        let fixture = try JSONDecoder().decode(Self.self, from: Data(contentsOf: casesURL))
        try #require(fixture.version == 1)
        try #require(!fixture.cases.isEmpty)
        return fixture.cases
    }
}

@Test("Shared URL fixture", arguments: try URLCases.load())
private func sharedURLCase(_ fixture: URLCase) {
    #expect(MessageURL.containsURL(in: fixture.text) == fixture.want)
}
