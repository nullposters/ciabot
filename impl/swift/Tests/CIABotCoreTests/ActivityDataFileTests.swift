import Foundation
import Testing
@testable import CIABotCore

/// Keep each file as raw JSON with its scalar types, including null.
enum ActivityFixtureValue: Codable, Sendable {
    case null, boolean(Bool), integer(Int64), number(Double), text(String), array([Self]), object([String: Self])
    init(from decoder: Decoder) throws {
        let value = try decoder.singleValueContainer()
        if value.decodeNil() { self = .null }
        else if let v = try? value.decode(Bool.self) { self = .boolean(v) }
        else if let v = try? value.decode(Int64.self) { self = .integer(v) }
        else if let v = try? value.decode(Double.self) { self = .number(v) }
        else if let v = try? value.decode(String.self) { self = .text(v) }
        else if let v = try? value.decode([Self].self) { self = .array(v) }
        else { self = .object(try value.decode([String: Self].self)) }
    }
    func encode(to encoder: Encoder) throws {
        var value = encoder.singleValueContainer()
        switch self {
        case .null: try value.encodeNil()
        case .boolean(let v): try value.encode(v)
        case .integer(let v): try value.encode(v)
        case .number(let v): try value.encode(v)
        case .text(let v): try value.encode(v)
        case .array(let v): try value.encode(v)
        case .object(let v): try value.encode(v)
        }
    }
}

@Suite struct ActivityDataFileTests {
    struct Fixture: Decodable {
        let invalid: [Row]
        struct Row: Decodable, CustomTestStringConvertible {
            let name: String
            var testDescription: String { name }
            let file: ActivityFixtureValue?
            let text: String?
        }
    }
    @Test(arguments: try SharedFixtures.load("data_file.json", as: Fixture.self).invalid)
    func invalid(_ row: Fixture.Row) throws {
        let data = try row.text.map { Data($0.utf8) } ?? JSONEncoder().encode(#require(row.file))
        #expect(throws: ActivityDataFile.Invalid.self, "\(row.name)") { try ActivityDataFile.decode(data) }
    }

    @Test func validationAndLimits() throws {
        let simple = #"{"ciabot_data":1,"dossiers":[{"user":"10","enlisted":1234.125,"days":[{"day":0,"totals":{}}]}]}"#
        let file = try ActivityDataFile.decode(Data(("\u{feff}\r\n" + simple).utf8))
        let person = try #require(file.dossiers?[10])
        #expect(person.days[0] == DossierTotals())
        #expect(person.enlistedAt.timeIntervalSince1970 == 1234.125)
        let invalid = simple.replacingOccurrences(of: #","totals":{}"#, with: "")
                            .replacingOccurrences(of: #""enlisted":1234.125"#, with: #""enlisted":true"#)
        let error = try #require(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data(invalid.utf8)) }
        #expect(error.problems.count == 2 && error.description.contains(".enlisted") && error.description.contains(".totals"))
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data([0xec, 0xe2])) }
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data(#"{"ciabot_data":1,}"#.utf8)) }
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data(#"{"ciabot_data":1,"anything":[1, ]}"#.utf8)) }
        let escaped = #"{"ciabot_data":1,"string":"quote \",} and slash \\,]"}"#
        #expect(try ActivityDataFile.decode(Data(escaped.utf8)).ignored == ["string"])
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data(repeating: 32, count: ActivityDataFile.maxBytes + 1)) }
        let badVersion = #"{"ciabot_data":true}"#
        #expect(throws: ActivityDataFile.Invalid.self) { try ActivityDataFile.decode(Data(badVersion.utf8)) }
        let extra = #"{"ciabot_data":1,"tallies":[{"name":"a","counts":[{"user":"18446744073709551615","count":18446744073709551615,"last":0.75,"colour":"blue"}]}]}"#
        let wide = try ActivityDataFile.decode(Data(extra.utf8))
        #expect(wide.ignored == ["tallies[0].counts[0].colour"])
        #expect(wide.tallies?["a"]?[.max]?.total == UInt64.max)
        #expect(try ActivityDataFile.decode(wide.encode()).tallies == wide.tallies)
        let oversized = DossierTotals(interests: [String(repeating: "a", count: ActivityDataFile.maxBytes): 1])
        let large = ActivityDataFile(dossiers: [1: .init(enlistedAt: person.enlistedAt, days: [0: oversized])])
        #expect(throws: ActivityDataFile.Invalid.self) { try large.encode() }
    }
}
