package struct ReactionValue: Sendable {
    package enum ValidationError: Error, CustomStringConvertible {
        case invalidLength
        case invalidSpelledWord
        case invalidEmoji

        package var description: String {
            switch self {
            case .invalidLength: "A reaction must be between 1 and 100 characters after trimming whitespace."
            case .invalidSpelledWord: "A spelled reaction takes up to 10 distinct regional-indicator letters."
            case .invalidEmoji: "Choose a Unicode emoji, a custom server emoji, or a word in regional-indicator letters."
            }
        }
    }

    package let stored: String
    /// Each entry is one Discord reaction. Spelled words keep their letter order.
    package let reactions: [String]
    package let isSpelling: Bool

    package init(_ raw: String) throws(ValidationError) {
        stored = raw.trimmingUnicodeWhitespace()
        let scalars = stored.unicodeScalars
        guard (1...100).contains(scalars.count) else { throw .invalidLength }

        let customEmoji = #/<a?:[A-Za-z0-9_]{2,32}:[0-9]{1,20}>/#.matchingSemantics(.unicodeScalar)
        isSpelling = scalars.allSatisfy { (0x1F1E6...0x1F1FF).contains($0.value) }
        if stored.wholeMatch(of: customEmoji) != nil {
            reactions = [stored]
        } else if isSpelling {
            guard scalars.count <= 10, Set(scalars).count == scalars.count else {
                throw .invalidSpelledWord
            }
            reactions = scalars.map { String($0) }
        } else {
            guard scalars.contains(where: { !$0.isASCII }), scalars.allSatisfy(Self.allowedInUnicodeEmoji) else {
                throw .invalidEmoji
            }
            reactions = [stored]
        }
    }

    private static func allowedInUnicodeEmoji(_ scalar: Unicode.Scalar) -> Bool {
        if scalar.properties.isWhitespace { return false }
        if !scalar.isASCII { return true }
        // Section 5.5 excludes ASCII letters and punctuation except for keycap bases.
        return scalar.properties.generalCategory == .control || ("0"..."9").contains(scalar)
            || scalar == "#" || scalar == "*"
    }
}

extension String {
    func trimmingUnicodeWhitespace() -> String {
        let scalars = unicodeScalars
        guard let first = scalars.firstIndex(where: { !$0.properties.isWhitespace }),
            let last = scalars.lastIndex(where: { !$0.properties.isWhitespace })
        else { return "" }
        return String(scalars[first...last])
    }
}
