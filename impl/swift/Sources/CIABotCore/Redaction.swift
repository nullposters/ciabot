package enum Redaction {
    package struct Chances: Sendable {
        package let base: Int
        package let escalation: Int
        package let max: Int

        package init(base: Int = 20, escalation: Int = 15, max: Int = 90) {
            self.base = base
            self.escalation = escalation
            self.max = max
        }

        package func percent(at occurrenceIndex: Int) -> Int {
            let cap = min(Swift.max(max, 0), 100)
            // Keep the product and sum at full width until the result is clamped.
            let (high, low) = escalation.multipliedFullWidth(by: occurrenceIndex)
            let (sum, carry) = low.addingReportingOverflow(UInt(bitPattern: base))
            let upper = high + (base < 0 ? -1 : 0) + (carry ? 1 : 0)
            if upper < 0 { return 0 }
            if upper > 0 { return cap }
            return Int(min(sum, UInt(cap)))
        }
    }

    package struct Result: Sendable {
        package let text: String
        package let found: Int
        package let redacted: Int

        package var changed: Bool { redacted > 0 }
    }

    private static let fallbackStyle = "[REDACTED]"
    private static let zeroWidthSpace: Unicode.Scalar = "\u{200B}"

    package static let defaultStyles = [
        fallbackStyle,
        "[REDACTED BY CIA]",
        "[REDACTED BY FBI]",
        "[REDACTED BY NSA]",
        "[REDACTED BY MI6]",
        "[REDACTED BY KGB]",
        "[EXPUNGED]",
        "[CLASSIFIED]",
        "[DATA EXPUNGED]",
        "[MESSAGE SCRUBBED BY THE CCP]",
        "[BLOCKED BY CIA]",
        "[REMOVED FOR NATIONAL SECURITY]",
        "[THIS WORD DOES NOT EXIST]",
        "████████",
        "********",
    ]

    package static func apply(
        to text: String,
        using matcher: Matcher,
        chances: Chances = Chances(),
        styles: [String] = []
    ) -> Result {
        apply(to: text, using: matcher, chances: chances, styles: styles) { upperBound in
            Int.random(in: 0 ..< upperBound)
        }
    }

    /// The draw receives a positive upper bound and must return an integer in `0 ..< upperBound`.
    package static func apply(
        to text: String,
        using matcher: Matcher,
        chances: Chances = Chances(),
        styles: [String] = [],
        draw: (_ upperBound: Int) throws -> Int
    ) rethrows -> Result {
        let occurrences = matcher.matches(in: text)
        let styles = styles.isEmpty ? defaultStyles : styles
        let source = text.unicodeScalars
        var output = ""
        var cursor = source.startIndex
        var redacted = 0

        for (index, occurrence) in occurrences.enumerated() {
            guard try draw(100) < chances.percent(at: index) else { continue }
            let style = clean(styles[try draw(styles.count)])
            let span = occurrence.span

            output.unicodeScalars.append(contentsOf: source[cursor ..< span.lowerBound])
            if output.unicodeScalars.last == "`" {
                output.unicodeScalars.append(zeroWidthSpace)
            }
            output.append("`\(style)`")
            if span.upperBound < source.endIndex, source[span.upperBound] == "`" {
                output.unicodeScalars.append(zeroWidthSpace)
            }
            cursor = span.upperBound
            redacted += 1
        }

        guard redacted > 0 else {
            return Result(text: text, found: occurrences.count, redacted: 0)
        }
        output.unicodeScalars.append(contentsOf: source[cursor...])
        return Result(text: output, found: occurrences.count, redacted: redacted)
    }

    private static func clean(_ style: String) -> String {
        let scalars = style.unicodeScalars.filter { $0 != "`" }
        guard let first = scalars.firstIndex(where: { !$0.properties.isWhitespace }),
            let last = scalars.lastIndex(where: { !$0.properties.isWhitespace })
        else {
            return fallbackStyle
        }
        return String(String.UnicodeScalarView(scalars[first ... last]))
    }
}
