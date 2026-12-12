import Testing

@testable import CIABotCore

private struct FakeQueryCase: Decodable, Sendable, CustomTestStringConvertible {
    let name: String
    let query: String
    let mask: String

    var testDescription: String { name }
}

@Test("Shared fake query mask", arguments: try SharedFixtures.cases("fake_query.json", as: FakeQueryCase.self))
private func sharedFakeQueryMask(_ fixture: FakeQueryCase) throws {
    let input = Array(fixture.query.unicodeScalars)
    let mask = Array(fixture.mask.unicodeScalars)
    let random = Array(FakeQuery.apply(to: fixture.query).unicodeScalars)
    var bounds: [Int] = []
    let scripted = FakeQuery.apply(to: fixture.query) { bound in
        bounds.append(bound)
        return bound - 1
    }
    let maximum = Array(scripted.unicodeScalars)
    try #require(input.count == mask.count)
    try #require(random.count == mask.count)
    try #require(maximum.count == mask.count)

    var expectedBounds: [Int] = []
    for index in mask.indices {
        let range: ClosedRange<Unicode.Scalar>
        switch mask[index] {
        case "-":
            range = input[index] ... input[index]
        case "a":
            range = "a" ... "z"
            expectedBounds.append(26)
        case "A":
            range = "A" ... "Z"
            expectedBounds.append(26)
        case "0":
            range = "0" ... "9"
            expectedBounds.append(10)
        default:
            Issue.record("Unknown mask character at index \(index)")
            return
        }
        #expect(range.contains(random[index]), "Random result at index \(index)")
        #expect(maximum[index] == range.upperBound, "Scripted result at index \(index)")
    }
    #expect(bounds == expectedBounds)
}

@Test("Faking the same query again draws anew for every value character")
private func repeatedFakeQuery() throws {
    var draws = [0, 1, 0, 25, 24, 9].makeIterator()
    var bounds: [Int] = []
    func draw(_ bound: Int) throws -> Int {
        bounds.append(bound)
        let next = draws.next()
        return try #require(next)
    }

    let first = try FakeQuery.apply(to: "?v=aA0", draw: draw)
    let second = try FakeQuery.apply(to: "?v=aA0", draw: draw)
    #expect(first == "?v=aB0")
    #expect(second == "?v=zY9")
    #expect(bounds == [26, 26, 10, 26, 26, 10])
    #expect(draws.next() == nil)
}

@Test("Percent escapes consume up to two scalars within the same parameter")
private func fakeQueryScalarEscapes() {
    let query = "?=b%Z&k=x%😀\u{301}B%?=7&q=e\u{301}"
    let expected = "?=a%Z&k=a%😀\u{301}A%?=0&q=a\u{301}"
    let result = FakeQuery.apply(to: query) { _ in 0 }
    #expect(result.utf8.elementsEqual(expected.utf8))
}
