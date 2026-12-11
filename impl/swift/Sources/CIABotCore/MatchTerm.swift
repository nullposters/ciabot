package enum MatchMode: String, Sendable {
    case word
    case substring

    package struct InvalidName: Error, Equatable {
        package let name: String
    }

    package static func parse(_ name: String?) throws -> Self {
        guard let name else { return .word }
        let normalized = String(String.UnicodeScalarView(MatchTerm.normalize(name)))
        guard let mode = Self(rawValue: normalized) else {
            throw InvalidName(name: name)
        }
        return mode
    }
}

package struct MatchTerm: Sendable {
    package let text: String
    package let mode: MatchMode
    let normalizedScalars: [Unicode.Scalar]

    package init(text: String, mode: MatchMode = .word) {
        self.text = text
        self.mode = mode
        normalizedScalars = Self.normalize(text)
    }

    /// The spelling stored by commands, with whitespace runs collapsed and case preserved.
    package static func cleanedText(_ text: String) -> String {
        var cleaned = String.UnicodeScalarView()
        var pendingSpace = false
        for scalar in text.unicodeScalars {
            if scalar.properties.isWhitespace {
                pendingSpace = !cleaned.isEmpty
                continue
            }
            if pendingSpace {
                cleaned.append(" ")
                pendingSpace = false
            }
            cleaned.append(scalar)
        }
        return String(cleaned)
    }

    fileprivate static func normalize(_ text: String) -> [Unicode.Scalar] {
        cleanedText(text).unicodeScalars.map(\.simpleLowercase)
    }
}

extension Unicode.Scalar {
    var simpleLowercase: Unicode.Scalar {
        // U+0130's unconditional full lowercase mapping adds a combining dot.
        // Its simple lowercase mapping is just U+0069, the first scalar.
        properties.lowercaseMapping.unicodeScalars.first ?? self
    }

    var isMatchWord: Bool {
        switch properties.generalCategory {
        case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter,
            .decimalNumber, .nonspacingMark:
            return true
        default:
            return self == "_"
        }
    }
}
