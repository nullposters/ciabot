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
    package var ignored = [String]()

    package static func decode(_ bytes: Data) throws -> Self {
        guard bytes.count <= maxBytes else { throw Invalid(problems: ["Data file exceeds 8 MiB (\(bytes.count) bytes)."]) }
        // Foundation also auto-detects UTF-16/32. A literal NUL cannot occur in UTF-8 JSON.
        guard !bytes.contains(0), String(data: bytes, encoding: .utf8) != nil else {
            throw Invalid(problems: ["Data file must be UTF-8 JSON."])
        }
        let raw = bytes.starts(with: [0xef, 0xbb, 0xbf]) ? Data(bytes.dropFirst(3)) : bytes
        guard !hasTrailingComma(raw), let object = try? JSONSerialization.jsonObject(with: raw) as? [String: Any] else {
            throw Invalid(problems: ["Expected a JSON object."])
        }
        return try ActivityReader().read(object)
    }

    /// Foundation accepts trailing commas even with JSON5 disabled. A comma inside a quoted value is ordinary text.
    private static func hasTrailingComma(_ bytes: Data) -> Bool {
        var quoted = false
        var escaped = false
        var afterComma = false
        for byte in bytes {
            if quoted {
                if escaped { escaped = false }
                else if byte == 0x5c { escaped = true }
                else if byte == 0x22 { quoted = false }
                continue
            }
            switch byte {
            case 9, 10, 13, 32: continue
            case 0x2c: afterComma = true
            case 0x5d, 0x7d:
                if afterComma { return true }
            default:
                afterComma = false
                quoted = byte == 0x22
            }
        }
        return false
    }

    package func encode() throws -> Data {
        var object: [String: Any] = ["ciabot_data": 1]
        switch pause {
        case .cleared: object["pause"] = NSNull()
        case .forever: object["pause"] = "forever"
        case .until(let date): object["pause"] = date.timeIntervalSince1970
        case nil: break
        }
        if let tallies {
            object["tallies"] = tallies.keys.sorted().map { name -> [String: Any] in
                let counts = tallies[name, default: [:]].sorted { $0.key < $1.key }.map { user, count -> [String: Any] in
                    ["user": String(user), "count": count.total, "last": count.lastCountedAt.timeIntervalSince1970]
                }
                return ["name": name, "counts": counts]
            }
        }
        if let dossiers {
            object["dossiers"] = dossiers.sorted { $0.key < $1.key }.map { user, file -> [String: Any] in
                let days = file.days.sorted { $0.key < $1.key }.map { day, t -> [String: Any] in
                    let totals: [String: Any] = ["messages": t.messages, "scored": t.scored, "redactions": t.redactions,
                                                 "hours": t.hours, "interests": t.interests, "channels": t.channels, "replies": t.replies]
                    return ["day": day, "totals": totals]
                }
                return ["user": String(user), "enlisted": file.enlistedAt.timeIntervalSince1970, "days": days]
            }
        }
        let bytes = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
        guard bytes.count <= Self.maxBytes else { throw Invalid(problems: ["Data export exceeds 8 MiB (\(bytes.count) bytes)."]) }
        return bytes
    }
}

private final class ActivityReader {
    typealias Object = [String: Any]
    var problems = [String]()
    var ignored = [String]()

    func read(_ object: Object) throws -> ActivityDataFile {
        unknown(object, path: "", keys: ["ciabot_data", "pause", "tallies", "dossiers"])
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
        guard problems.isEmpty else { throw ActivityDataFile.Invalid(problems: problems) }
        file.ignored = ignored.sorted()
        return file
    }

    private func unknown(_ object: Object, path: String, keys: Set<String>) {
        for key in object.keys.sorted() where !keys.contains(key) {
            ignored.append(path.isEmpty ? key : path + "." + key)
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

    private func id(_ value: Any?, at path: String) -> UInt64? {
        guard let text = value as? String, text.utf8.allSatisfy({ (48...57).contains($0) }),
              let id = UInt64(text), id != 0 else {
            problems.append("\(path) must be a nonzero decimal ID string.")
            return nil
        }
        return id
    }

    private func unsigned(_ raw: Any?) -> UInt64? {
        guard let number = raw as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else { return nil }
        return UInt64(number.stringValue)
    }

    private func whole(_ raw: Any?, at path: String, positive: Bool = false) -> Int? {
        guard let n = unsigned(raw), let count = Int(exactly: n), !positive || count > 0 else {
            problems.append("\(path) must be \(positive ? "a positive" : "a nonnegative") integer.")
            return nil
        }
        return count
    }

    private func time(_ raw: Any?, at path: String) -> Date? {
        guard let n = raw as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID(), n.doubleValue.isFinite, n.doubleValue >= 0 else {
            problems.append("\(path) must be a nonnegative time in Unix seconds.")
            return nil
        }
        return Date(timeIntervalSince1970: n.doubleValue)
    }

    private func totals(_ raw: Any?, at path: String) -> DossierTotals? {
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
        for (key, field) in [("channels", \DossierTotals.channels), ("replies", \.replies), ("interests", \.interests)] {
            guard let raw = object[key] else { continue }
            let mp = "\(path).\(key)"
            guard let map = raw as? Object else { problems.append("\(mp) must be an object."); continue }
            var counts = [String: Int]()
            for label in map.keys.sorted() {
                let n = whole(map[label], at: "\(mp).\(label)", positive: true)
                let normalized = key == "interests" ? label : id(label, at: "\(mp).\(label)").map(String.init)
                if let normalized, let n {
                    if counts.updateValue(n, forKey: normalized) != nil { problems.append("\(mp) repeats ID \(normalized).") }
                }
            }
            t[keyPath: field] = counts
        }
        return t
    }
}
