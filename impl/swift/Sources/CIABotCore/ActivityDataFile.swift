import CoreFoundation
import Foundation

/// The portable activity document. A missing section and an explicit empty replacement stay distinct.
package struct ActivityDataFile: Sendable {
    package static let maxBytes = 8 * 1024 * 1024
    package struct Invalid: Error, CustomStringConvertible {
        package let problems: [String]
        package var description: String { problems.joined(separator: "\n") }
    }
    enum Pause: Equatable, Sendable { case cleared, forever, until(Date) }
    var pause: Pause?
    var tallies: [String: [UInt64: TallyCount]]?
    var dossiers: [UInt64: DossierSnapshot]?
    var raads: [UInt64: Int]?
    package var ignored = [String]()

    package static func decode(_ bytes: Data) throws -> Self {
        guard bytes.count <= maxBytes else { throw Invalid(problems: ["Data file exceeds 8 MiB (\(bytes.count) bytes)."]) }
        // Foundation also auto-detects UTF-16/32. A literal NUL cannot occur in UTF-8 JSON.
        guard !bytes.contains(0), String(data: bytes, encoding: .utf8) != nil else {
            throw Invalid(problems: ["Data file must be UTF-8 JSON."])
        }
        let raw = bytes.starts(with: [0xef, 0xbb, 0xbf]) ? Data(bytes.dropFirst(3)) : bytes
        guard let object = try? JSONSerialization.jsonObject(with: ActivityKeys.read(raw)) as? [String: Any] else {
            throw Invalid(problems: ["Expected a JSON object."])
        }
        return try ActivityReader().read(object)
    }

    package func encode() throws -> Data {
        let bytes = try ActivityKeys.write(jsonObject)
        guard bytes.count <= Self.maxBytes else { throw Invalid(problems: ["Data export exceeds 8 MiB (\(bytes.count) bytes)."]) }
        return bytes
    }

    var jsonObject: [String: Any] {
        var object: [String: Any] = ["ciabot_data": 1]
        switch pause {
        case .cleared: object["pause"] = NSNull()
        case .forever: object["pause"] = "forever"
        case .until(let date): object["pause"] = date.timeIntervalSince1970
        case nil: break
        }
        if let tallies {
            object["tallies"] = tallies.keys.sorted().map { name -> [String: Any] in
                ["name": name, "counts": Self.countsObject(tallies[name, default: [:]])]
            }
        }
        if let raads {
            object["raads"] = raads.sorted { $0.key < $1.key }.map { user, score -> [String: Any] in
                ["user": String(user), "score": score]
            }
        }
        if let dossiers {
            object["dossiers"] = dossiers.sorted { $0.key < $1.key }.map { user, file -> [String: Any] in
                ["user": String(user), "enlisted": file.enlistedAt.timeIntervalSince1970, "days": Self.daysObject(file.days)]
            }
        }
        return object
    }

    static func countsObject(_ counts: [UInt64: TallyCount]) -> [[String: Any]] {
        counts.sorted { $0.key < $1.key }.map { user, count in
            ["user": String(user), "count": count.total, "last": count.lastCountedAt.timeIntervalSince1970]
        }
    }

    static func daysObject(_ days: [Int: DossierTotals]) -> [[String: Any]] {
        days.sorted { $0.key < $1.key }.map { ["day": $0.key, "totals": totalsObject($0.value)] }
    }

    static func totalsObject(_ totals: DossierTotals) -> [String: Any] {
        let interests = Dictionary(uniqueKeysWithValues: totals.interests.counts.map {
            (ActivityKeys.protect(String(decoding: $0.key, as: UTF8.self)), $0.value)
        })
        return ["messages": totals.messages, "scored": totals.scored, "redactions": totals.redactions, "hours": totals.hours,
                "interests": interests, "channels": totals.channels, "replies": totals.replies]
    }
}

/// Foundation merges canonically equivalent object keys. Give non-ASCII keys a reversible
/// ASCII spelling only while JSONSerialization owns the object. Escape the marker itself
/// as well, so an ordinary interest can never impersonate an encoded one.
enum ActivityKeys {
    static func protect(_ name: String) -> String {
        guard name.utf8.first == 0x7e || name.utf8.contains(where: { $0 >= 128 }) else { return name }
        return "~" + Data(name.utf8).base64EncodedString()
    }

    static func restore(_ key: String) -> String {
        guard key.utf8.first == 0x7e, let bytes = Data(base64Encoded: String(key.dropFirst())) else { return key }
        return String(decoding: bytes, as: UTF8.self)
    }

    static func read(_ raw: Data) throws -> Data {
        try rewrite(raw, transform: protect)
    }

    static func write(_ object: [String: Any]) throws -> Data {
        let bytes = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
        guard bytes.contains(0x7e) else { return bytes }
        return try rewrite(bytes, transform: restore)
    }

    /// Locate quoted object keys. Foundation still decodes the string escapes, validates
    /// the entire document and reads all values. It otherwise accepts trailing commas.
    private static func rewrite(_ data: Data, transform: (String) -> String) throws -> Data {
        let bytes = Array(data)
        var result = Data()
        var start = 0, copied = 0
        var quoted = false, escaped = false, special = false, afterComma = false
        let decoder = JSONDecoder(), encoder = JSONEncoder()
        for (index, byte) in bytes.enumerated() {
            if quoted {
                if escaped { escaped = false }
                else if byte == 0x5c { escaped = true; special = true }
                else if byte == 0x22 {
                    quoted = false
                    guard special else { continue }
                    var next = index + 1
                    while next < bytes.count, [9, 10, 13, 32].contains(bytes[next]) { next += 1 }
                    guard next < bytes.count, bytes[next] == 0x3a else { continue }
                    let key = try decoder.decode(String.self, from: Data(bytes[start...index]))
                    result.append(contentsOf: bytes[copied..<start])
                    result.append(try encoder.encode(transform(key)))
                    copied = index + 1
                } else if byte >= 128 || byte == 0x7e { special = true }
                continue
            }
            switch byte {
            case 9, 10, 13, 32: continue
            case 0x2c: afterComma = true
            case 0x5d, 0x7d:
                if afterComma { throw ActivityDataFile.Invalid(problems: ["Trailing comma in JSON."]) }
            default:
                afterComma = false
                if byte == 0x22 { quoted = true; special = false; start = index }
            }
        }
        guard copied != 0 else { return data }
        result.append(contentsOf: bytes[copied...])
        return result
    }
}

final class ActivityReader {
    typealias Object = [String: Any]
    var problems = [String]()
    var ignored = [String]()

    func read(_ object: Object) throws -> ActivityDataFile {
        unknown(object, path: "", keys: ["ciabot_data", "pause", "tallies", "dossiers", "raads"])
        if unsigned(object["ciabot_data"]) != 1 { problems.append("ciabot_data must be the integer 1.") }
        var file = ActivityDataFile()
        if let pause = object["pause"] {
            if pause is NSNull { file.pause = .cleared }
            else if pause as? String == "forever" { file.pause = .forever }
            else if let time = time(pause, at: "pause") { file.pause = .until(time) }
        }
        if let raw = object["tallies"] {
            var tallies = [String: [UInt64: TallyCount]]()
            for (path, tally) in items(raw, at: "tallies", keys: ["name", "counts"]) {
                var counts = [UInt64: TallyCount]()
                var users = Set<UInt64>()
                for (cp, count) in items(tally["counts"], at: path + ".counts", keys: ["user", "count", "last"]) {
                    let user = id(count["user"], at: cp + ".user")
                    let last = time(count["last"], at: cp + ".last")
                    let n = unsigned(count["count"])
                    if n == nil || n == 0 { problems.append("\(cp).count must be a positive integer.") }
                    if let user, !users.insert(user).inserted { problems.append("\(cp).user is counted twice.") }
                    if let user, let last, let n, n > 0 { counts[user] = .init(total: n, lastCountedAt: last) }
                }
                guard let name = tally["name"] as? String,
                    name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) != nil else {
                    problems.append("\(path).name must be a valid tally name.")
                    continue
                }
                if tallies.updateValue(counts, forKey: name) != nil { problems.append("\(path).name is listed twice.") }
            }
            file.tallies = tallies
        }
        if let raw = object["dossiers"] {
            var files = [UInt64: DossierSnapshot]()
            var users = Set<UInt64>()
            for (path, person) in items(raw, at: "dossiers", keys: ["user", "enlisted", "days"]) {
                let user = id(person["user"], at: path + ".user")
                if let user, !users.insert(user).inserted { problems.append("\(path).user has two dossiers.") }
                let enlisted = time(person["enlisted"], at: path + ".enlisted")
                var days = [Int: DossierTotals]()
                var listedDays = Set<Int>()
                for (dp, item) in items(person["days"], at: path + ".days", keys: ["day", "totals"]) {
                    let day = whole(item["day"], at: dp + ".day")
                    let totals = totals(item["totals"], at: dp + ".totals")
                    if let day, !listedDays.insert(day).inserted { problems.append("\(dp).day is listed twice.") }
                    if let day, let totals { days[day] = totals }
                }
                if let user, let enlisted { files[user] = .init(enlistedAt: enlisted, days: days) }
            }
            file.dossiers = files
        }
        if let raw = object["raads"] {
            var scores = [UInt64: Int]()
            var users = Set<UInt64>()
            for (path, entry) in items(raw, at: "raads", keys: ["user", "score"]) {
                let user = id(entry["user"], at: path + ".user")
                if let user, !users.insert(user).inserted { problems.append("\(path).user has two RAADS-R scores.") }
                guard let rawScore = entry["score"] as? NSNumber,
                      !["d", "f"].contains(String(cString: rawScore.objCType)),
                      let number = unsigned(rawScore), let score = Int(exactly: number),
                      RaadsCommands.scores.contains(score) else {
                    problems.append("\(path).score must be a whole number from 0 to 240.")
                    continue
                }
                if let user { scores[user] = score }
            }
            file.raads = scores
        }
        guard problems.isEmpty else { throw ActivityDataFile.Invalid(problems: problems) }
        file.ignored = ignored.sorted()
        return file
    }

    private func unknown(_ object: Object, path: String, keys: Set<String>) {
        for key in object.keys.sorted() where !keys.contains(key) {
            let name = ActivityKeys.restore(key)
            ignored.append(path.isEmpty ? name : path + "." + name)
        }
    }

    private func items(_ raw: Any?, at path: String, keys: Set<String>) -> [(String, Object)] {
        guard let list = raw as? [Any] else {
            problems.append("\(path) must be an array.")
            return []
        }
        return list.enumerated().compactMap { index, value in
            let here = "\(path)[\(index)]"
            guard let item = value as? Object else { problems.append("\(here) must be an object."); return nil }
            unknown(item, path: here, keys: keys)
            return (here, item)
        }
    }

    func id(_ value: Any?, at path: String) -> UInt64? {
        guard let text = value as? String, text.utf8.allSatisfy({ (48...57).contains($0) }),
              let id = UInt64(text), id != 0 else {
            problems.append("\(path) must be a nonzero decimal ID string.")
            return nil
        }
        return id
    }

    func unsigned(_ raw: Any?) -> UInt64? {
        guard let number = raw as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else { return nil }
        return UInt64(number.stringValue)
    }

    func whole(_ raw: Any?, at path: String, positive: Bool = false) -> Int? {
        guard let n = unsigned(raw), let count = Int(exactly: n), !positive || count > 0 else {
            problems.append("\(path) must be \(positive ? "a positive" : "a nonnegative") integer.")
            return nil
        }
        return count
    }

    func time(_ raw: Any?, at path: String) -> Date? {
        guard let n = raw as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID(), n.doubleValue.isFinite, n.doubleValue >= 0 else {
            problems.append("\(path) must be a nonnegative time in Unix seconds.")
            return nil
        }
        return Date(timeIntervalSince1970: n.doubleValue)
    }

    func totals(_ raw: Any?, at path: String) -> DossierTotals? {
        guard let object = raw as? Object else { problems.append("\(path) must be an object."); return nil }
        unknown(object, path: path, keys: ["messages", "scored", "redactions", "hours", "channels", "interests", "replies"])
        var t = DossierTotals()
        for (key, field) in [("messages", \DossierTotals.messages), ("scored", \.scored), ("redactions", \.redactions)] {
            if let raw = object[key], let n = whole(raw, at: "\(path).\(key)") { t[keyPath: field] = n }
        }
        if let hours = object["hours"] {
            if let values = hours as? [Any], values.count == 24 {
                t.hours = values.enumerated().compactMap { whole($0.element, at: "\(path).hours[\($0.offset)]") }
            } else { problems.append("\(path).hours needs exactly 24 integers.") }
        }
        if let raw = object["interests"] {
            if let map = raw as? Object {
                for key in map.keys.sorted() {
                    let label = ActivityKeys.restore(key)
                    t.interests[label] = whole(map[key], at: "\(path).interests.\(label)", positive: true)
                }
            } else { problems.append("\(path).interests must be an object.") }
        }
        for (key, field) in [("channels", \DossierTotals.channels), ("replies", \.replies)] {
            guard let raw = object[key] else { continue }
            let mp = "\(path).\(key)"
            guard let map = raw as? Object else { problems.append("\(mp) must be an object."); continue }
            var counts = [String: Int]()
            for label in map.keys.sorted() {
                let n = whole(map[label], at: "\(mp).\(label)", positive: true)
                let normalized = id(label, at: "\(mp).\(label)").map(String.init)
                if let normalized, let n {
                    if counts.updateValue(n, forKey: normalized) != nil { problems.append("\(mp) repeats ID \(normalized).") }
                }
            }
            t[keyPath: field] = counts
        }
        return t
    }
}
