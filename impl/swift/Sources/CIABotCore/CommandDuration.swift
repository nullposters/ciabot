package enum CommandDuration {
    package enum Pause: Equatable, Sendable {
        case forever
        case seconds(Int)
    }

    package enum ValidationError: Error, Equatable, CustomStringConvertible {
        case invalidFormat
        case zeroPause
        case pauseTooLong
        case cooldownTooLong

        package var description: String {
            switch self {
            case .invalidFormat: "Use whole numbers with s, m, h, d or w, like 30m or 1h30m."
            case .zeroPause: "A pause must be longer than zero."
            case .pauseTooLong: "A pause can last up to 100 years. Use `forever` for a longer pause."
            case .cooldownTooLong: "A cooldown can last up to 7 days."
            }
        }
    }

    package static func parsePause(_ raw: String) throws(ValidationError) -> Pause {
        let text = raw.trimmingUnicodeWhitespace().lowercased()
        if text == "forever" { return .forever }
        let total = try seconds(in: text, maximum: 100 * 365 * 86_400, limitError: .pauseTooLong)
        guard total > 0 else { throw .zeroPause }
        return .seconds(total)
    }

    package static func parseCooldown(_ raw: String) throws(ValidationError) -> Int {
        let text = raw.trimmingUnicodeWhitespace().lowercased()
        if text == "off" || text == "0" { return 0 }
        return try seconds(in: text, maximum: 7 * 86_400, limitError: .cooldownTooLong)
    }

    private static let unitSeconds: [Substring: Int] = [
        "s": 1, "m": 60, "h": 3_600, "d": 86_400, "w": 7 * 86_400,
    ]

    private static func seconds(
        in text: String, maximum: Int, limitError: ValidationError
    ) throws(ValidationError) -> Int {
        guard !text.isEmpty else { throw .invalidFormat }
        var remaining = text[...]
        var total = 0
        let component = #/([0-9]+)([a-z])[ ]*/#.matchingSemantics(.unicodeScalar)
        while !remaining.isEmpty {
            guard let part = remaining.prefixMatch(of: component),
                let unit = unitSeconds[part.2]
            else { throw .invalidFormat }
            // Bound the component before multiplying or adding it to the running total.
            guard let count = Int(part.1), count <= (maximum - total) / unit else { throw limitError }
            total += count * unit
            remaining = remaining[part.range.upperBound...]
        }
        return total
    }
}
