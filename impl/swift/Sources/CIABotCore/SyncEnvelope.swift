import Foundation

enum SyncEvent: Sendable {
    case settings(String)
    case pause(ActivityDataFile.Pause)
    case count(tally: String, user: UInt64, message: UInt64, at: Date)
    case counts(tally: String, counts: [UInt64: TallyCount])
    case record(user: UInt64, message: UInt64, day: Int, totals: DossierTotals)
    case dossier(user: UInt64, enlisted: Date?, days: [Int: DossierTotals]?)
    case raads(user: UInt64, score: Int?)
    case state(settings: String, data: ActivityDataFile)
    case invalid, unknown
}

package struct SyncEnvelope: Sendable {
    let events: [SyncEvent]
    let dossierGenerations: [Int: UUID]

    init(events: [SyncEvent], dossierGenerations: [Int: UUID] = [:]) {
        self.events = events
        self.dossierGenerations = dossierGenerations
    }

    package static func accepts(author: UInt64, bot: UInt64, peers: Set<UInt64>, isBot: Bool, webhook: Bool) -> Bool {
        !webhook && isBot && (author == bot || peers.contains(author))
    }

    package static func matches(channel: UInt64, configuredChannel: UInt64, filenames: [String]) -> Bool {
        channel == configuredChannel && filenames == ["sync.json"]
    }

    package static func decode(_ data: Data, guild: UInt64) -> Self? {
        guard data.count <= ActivityDataFile.maxBytes, !data.contains(0), String(data: data, encoding: .utf8) != nil,
              let raw = try? ActivityKeys.read(data),
              let object = try? JSONSerialization.jsonObject(with: raw) as? [String: Any] else { return nil }
        let reader = ActivityReader()
        guard reader.unsigned(object["ciabot_sync"]) == 1,
              reader.id(object["server"], at: "server") == guild,
              let array = object["events"] as? [Any], array.count <= 1_000 else { return nil }
        let events = array.map { (try? decodeEvent($0)) ?? .invalid }
        var generations: [Int: UUID] = [:]
        for (index, event) in events.enumerated() {
            switch event {
            case .record, .dossier(_, .some, nil):
                if let value = (array[index] as? [String: Any])?["generation"] as? String {
                    generations[index] = UUID(uuidString: value)
                }
            default: break
            }
        }
        return Self(events: events, dossierGenerations: generations)
    }

    private static func decodeEvent(_ raw: Any) throws -> SyncEvent {
        guard let fields = raw as? [String: Any], let type = fields["type"] as? String else { return .invalid }
        let reader = ActivityReader()
        func id(_ key: String) -> UInt64? { reader.id(fields[key], at: key) }
        func settings(_ key: String) -> String? {
            guard let text = fields[key] as? String, text.utf8.count <= SettingsFile.limit else { return nil }
            return text
        }
        // Use the portable activity reader for compound fields. It also detects duplicate
        // user IDs and days, and preserves distinct Unicode spellings in interest maps.
        switch type {
        case "settings":
            guard let file = settings("file") else { return .invalid }
            return .settings(file)
        case "pause":
            guard let raw = fields["pause"],
                  let pause = try reader.read(["ciabot_data": 1, "pause": raw]).pause else { return .invalid }
            return .pause(pause)
        case "count":
            guard let name = fields["tally"] as? String, let user = id("user"), let message = id("message"),
                  let at = reader.time(fields["at"], at: "at"),
                  name.wholeMatch(of: #/[a-z0-9_-]{1,32}/#.matchingSemantics(.unicodeScalar)) != nil else { return .invalid }
            return .count(tally: name, user: user, message: message, at: at)
        case "counts":
            guard let name = fields["tally"] as? String, let raw = fields["counts"] else { return .invalid }
            let file = try reader.read(["ciabot_data": 1, "tallies": [["name": name, "counts": raw]]])
            guard let counts = file.tallies?[name] else { return .invalid }
            return .counts(tally: name, counts: counts)
        case "record":
            guard let user = id("user"), let message = id("message"),
                  let day = reader.whole(fields["day"], at: "day"),
                  let totals = reader.totals(fields["totals"], at: "totals"), reader.problems.isEmpty else { return .invalid }
            return .record(user: user, message: message, day: day, totals: totals)
        case "dossier":
            guard let user = id("user"), let raw = fields["enlisted"] else { return .invalid }
            if raw is NSNull { return .dossier(user: user, enlisted: nil, days: nil) }
            guard let enlisted = reader.time(raw, at: "enlisted") else { return .invalid }
            guard let days = fields["days"] else { return .dossier(user: user, enlisted: enlisted, days: nil) }
            let person: [String: Any] = ["user": String(user), "enlisted": raw, "days": days]
            let file = try reader.read(["ciabot_data": 1, "dossiers": [person]])
            guard let snapshot = file.dossiers?[user] else { return .invalid }
            return .dossier(user: user, enlisted: enlisted, days: snapshot.days)
        case "raads":
            guard let user = id("user"), let raw = fields["score"] else { return .invalid }
            if raw is NSNull { return .raads(user: user, score: nil) }
            let file = try reader.read(["ciabot_data": 1, "raads": [["user": String(user), "score": raw]]])
            guard let score = file.raads?[user] else { return .invalid }
            return .raads(user: user, score: score)
        case "state":
            guard let text = settings("settings"), let object = fields["data"] as? [String: Any] else { return .invalid }
            return .state(settings: text, data: try reader.read(object))
        default:
            return .unknown
        }
    }

    static func encode(guild: UInt64, events: [SyncEvent], dossierGenerations: [Int: UUID] = [:]) throws -> Data {
        guard events.count <= 1_000 else { throw TransferError("Sync message exceeds 1,000 events.") }
        let objects = try events.enumerated().map { index, event in
            try eventObject(event, generation: dossierGenerations[index])
        }
        let bytes = try ActivityKeys.write(["ciabot_sync": 1, "server": String(guild), "events": objects])
        guard bytes.count <= ActivityDataFile.maxBytes else { throw TransferError("Sync attachment exceeds 8 MiB (\(bytes.count) bytes).") }
        return bytes
    }

    static func encodeEvent(_ event: SyncEvent, generation: UUID? = nil) throws -> Data {
        try ActivityKeys.write(eventObject(event, generation: generation))
    }

    private static func eventObject(_ event: SyncEvent, generation: UUID?) throws -> [String: Any] {
        switch event {
        case .settings(let file):
            return ["type": "settings", "file": file]
        case .pause(let pause):
            switch pause {
            case .cleared: return ["type": "pause", "pause": NSNull()]
            case .forever: return ["type": "pause", "pause": "forever"]
            case .until(let date): return ["type": "pause", "pause": date.timeIntervalSince1970]
            }
        case let .count(name, user, message, at):
            return ["type": "count", "tally": name, "user": String(user), "message": String(message), "at": at.timeIntervalSince1970]
        case let .counts(name, counts):
            return ["type": "counts", "tally": name, "counts": ActivityDataFile.countsObject(counts)]
        case let .record(user, message, day, totals):
            var object: [String: Any] = ["type": "record", "user": String(user), "message": String(message),
                                         "day": day, "totals": ActivityDataFile.totalsObject(totals)]
            object["generation"] = generation?.uuidString
            return object
        case let .dossier(user, enlisted, days):
            var object: [String: Any] = ["type": "dossier", "user": String(user), "enlisted": enlisted.map { $0.timeIntervalSince1970 as Any } ?? NSNull()]
            if let days { object["days"] = ActivityDataFile.daysObject(days) }
            object["generation"] = generation?.uuidString
            return object
        case let .raads(user, score):
            return ["type": "raads", "user": String(user), "score": score.map { $0 as Any } ?? NSNull()]
        case let .state(settings, data):
            return ["type": "state", "settings": settings, "data": data.jsonObject]
        case .invalid, .unknown:
            throw TransferError("Cannot send an unrecognized sync event.")
        }
    }
}
