import Foundation

package enum DossierRenderer {
    /// A 90-day sum of valid Int-sized imports can itself exceed Int.max.
    private struct Window {
        var messages: Decimal = 0, scored: Decimal = 0, redactions: Decimal = 0
        var hours = Array(repeating: Decimal.zero, count: 24)
        var interests: [Data: Decimal] = [:]
        var channels: [String: Decimal] = [:], replies: [String: Decimal] = [:]

        init(_ days: [DossierTotals]) {
            for day in days {
                messages += Decimal(day.messages)
                scored += Decimal(day.scored)
                redactions += Decimal(day.redactions)
                for (hour, count) in day.hours.prefix(24).enumerated() { hours[hour] += Decimal(count) }
                for (key, count) in day.interests.counts { interests[key, default: 0] += Decimal(count) }
                for (key, count) in day.channels { channels[key, default: 0] += Decimal(count) }
                for (key, count) in day.replies { replies[key, default: 0] += Decimal(count) }
            }
        }
    }

    package static func render(userID: UInt64, displayName: String, daysEnlisted: Int, totals: DossierTotals,
                               interests: [String], state: TopicScoring.State,
                               topTally: (name: String, count: UInt64)? = nil) -> String {
        render(userID: userID, displayName: displayName, daysEnlisted: daysEnlisted, days: [totals],
               interests: interests, state: state, topTally: topTally)
    }

    package static func render(userID: UInt64, displayName: String, daysEnlisted: Int, days: [DossierTotals],
                               interests: [String], state: TopicScoring.State,
                               topTally: (name: String, count: UInt64)? = nil) -> String {
        let clearance = daysEnlisted < 14 ? "PROVISIONAL" : (daysEnlisted < 60 ? "RESTRICTED" : "COMPARTMENTED")
        let number = String(format: "%04d", Int(userID % 10_000))
        var lines = ["**FILE #\(number) — \(escapedUppercase(displayName))** · Clearance: \(clearance)"]
        let window = Window(days)
        guard window.messages > 0 else {
            return (lines + ["No activity on file yet. The agency is patient.", "Threat level: **GREEN**"]).joined(separator: "\n")
        }
        let shown = top(DossierInterests.all(interests).compactMap { topic in
            window.interests[Data(topic.name.utf8)].map { (key: topic.name, value: $0) }
        })
        let start: String
        if window.scored == 0, case let .unavailable(reason) = state {
            start = "not assessed (the topic model is \(reason))"
        } else if shown.isEmpty {
            start = "none established yet"
        } else {
            start = shown.map { "\($0.key) \(share($0.value, of: window.scored))" }.joined(separator: " · ")
        }
        lines.append("• Interests: " + start)

        var traits: [String] = []
        let enlisted = Decimal(min(max(daysEnlisted, 1), 90))
        if window.messages >= 25 * enlisted { traits.append("high-volume output") }
        else if window.messages < 2 * enlisted { traits.append("low-volume output") }
        let units = window.messages == 1 ? "message" : "messages"
        var activity = "• Activity: \(grouped(window.messages)) \(units) in 90 days"
        if window.messages >= 20 {
            let pattern = activityPattern(window.hours)
            activity += " · " + pattern.description
            traits.append(pattern.trait)
        }
        lines.append(activity)
        lines.append("• Channels: " + top(window.channels).map {
            "<#\($0.key)> \(share($0.value, of: window.messages))"
        }.joined(separator: " · "))
        let associates = top(window.replies)
        if !associates.isEmpty {
            lines.append("• Known associates: " + associates.map { "<@\($0.key)> (\(grouped($0.value)))" }.joined(separator: " · "))
        }
        var redactions = "• Redactions: " + grouped(window.redactions)
        if let topTally, topTally.count > 0 {
            redactions += " · top tally: \(topTally.name) (\(grouped(Decimal(topTally.count))))"
        }
        lines.append(redactions)
        if let first = shown.first, window.scored > 0 {
            traits.append(10 * first.value >= 3 * window.scored ? "a persistent interest in " + first.key : "broad interests")
        }
        var assessment = "Subject's profile is unremarkable, which is itself remarkable."
        if let last = traits.last {
            let rest = traits.dropLast()
            assessment = "Subject exhibits " + (rest.isEmpty ? last : rest.joined(separator: ", ") + " and " + last) + "."
        }
        if let first = associates.first { assessment += " Frequent contact with <@\(first.key)> noted." }
        let threat: String
        if window.redactions == 0 { threat = "GREEN" }
        else if 100 * window.redactions < 5 * window.messages { threat = "YELLOW" }
        else if 100 * window.redactions < 15 * window.messages { threat = "ORANGE" }
        else { threat = "RED" }
        lines.append("Assessment: \(assessment) Threat level: **\(threat)**")
        return lines.joined(separator: "\n")
    }

    private static func activityPattern(_ hours: [Decimal]) -> (description: String, trait: String) {
        let windows = (0..<24).map { start in (0..<4).reduce(Decimal.zero) { $0 + hours[(start + $1) % 24] } }
        var peak = 0, quiet = 0
        for start in windows.indices {
            if windows[start] > windows[peak] { peak = start }
            if windows[start] < windows[quiet] { quiet = start }
        }
        if 2 * windows[peak] <= 3 * windows[quiet] {
            return ("spread across the day, no quiet period", "no observable rest period")
        }
        func range(_ start: Int) -> String { String(format: "%02d:00–%02d:00 UTC", start, (start + 4) % 24) }
        let mid = (peak + 2) % 24
        let trait = (mid >= 22 || mid < 4) ? "nocturnal activity" : (mid < 9 ? "early-morning activity" : "regular daytime activity")
        return ("most active " + range(peak) + " · quietest " + range(quiet), trait)
    }

    private static func top(_ counts: some Sequence<(key: String, value: Decimal)>) -> ArraySlice<(key: String, value: Decimal)> {
        counts.filter { $0.value > 0 }.sorted {
            $0.value == $1.value ? $0.key.utf8.lexicographicallyPrecedes($1.key.utf8) : $0.value > $1.value
        }.prefix(4)
    }

    private static func share(_ count: Decimal, of total: Decimal) -> String {
        guard total > 0 else { return "0%" }
        var value = count * 100 / total
        var rounded = Decimal.zero
        NSDecimalRound(&rounded, &value, 0, .plain)
        return grouped(rounded) + "%"
    }

    private static func grouped(_ value: Decimal) -> String {
        let digits = NSDecimalNumber(decimal: value).stringValue
        var result = ""
        for (offset, digit) in digits.enumerated() {
            if offset > 0, (digits.count - offset).isMultiple(of: 3) { result += "," }
            result.append(digit)
        }
        return result
    }

    private static func escapedUppercase(_ text: String) -> String {
        let markdown = Set("\\*_~`|[]()<>#".unicodeScalars)
        var result = String.UnicodeScalarView()
        for scalar in text.unicodeScalars {
            if markdown.contains(scalar) { result.append("\\") }
            let upper = scalar.properties.uppercaseMapping.unicodeScalars
            result.append(upper.count == 1 ? upper.first! : scalar)
        }
        return String(result)
    }
}
