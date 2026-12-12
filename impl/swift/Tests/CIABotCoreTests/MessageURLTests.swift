import Testing

@testable import CIABotCore

private struct URLCase: Decodable, Sendable, CustomTestStringConvertible {
    let name: String
    let text: String
    let want: Bool

    var testDescription: String { name }
}

@Test("Shared URL fixture", arguments: try SharedFixtures.cases("url.json", as: URLCase.self))
private func sharedURLCase(_ fixture: URLCase) {
    #expect(MessageURL.containsURL(in: fixture.text) == fixture.want)
}
