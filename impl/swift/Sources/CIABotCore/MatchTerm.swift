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

    fileprivate static func normalize(_ text: String) -> [Unicode.Scalar] {
        var normalized: [Unicode.Scalar] = []
        var pendingSpace = false
        for scalar in text.unicodeScalars {
            if scalar.properties.isWhitespace {
                pendingSpace = !normalized.isEmpty
                continue
            }
            if pendingSpace {
                normalized.append(" ")
                pendingSpace = false
            }
            normalized.append(scalar.simpleLowercase)
        }
        return normalized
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
