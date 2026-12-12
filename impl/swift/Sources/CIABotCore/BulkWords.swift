package enum BulkWords {
    package struct Result: Sendable {
        package var words: [MatchTerm]
        package var added = 0
        package var alreadyListed = 0
        package var repeated = 0
        package var tooLong = 0
        package var cut = 0
        package var last: String?
    }

    package static func edit(_ current: [MatchTerm], input: String, mode: MatchMode = .word) throws -> Result {
        guard input.unicodeScalars.count <= 6_000 else {
            throw CommandInputError("Bulk input exceeds 6000 characters.")
        }
        let listed = Set(current.map(\.normalizedScalars))
        var seen = Set<[Unicode.Scalar]>()
        var result = Result(words: current)
        for field in input.unicodeScalars.split(separator: ",") {
            let text = MatchTerm.cleanedText(String(field))
            guard !text.isEmpty else { continue }
            let term = MatchTerm(text: text, mode: mode)
            if text.unicodeScalars.count > 100 {
                result.tooLong += 1
            } else if !seen.insert(term.normalizedScalars).inserted {
                result.repeated += 1
            } else if listed.contains(term.normalizedScalars) {
                result.alreadyListed += 1
            } else if result.words.count >= GuildSettings.maxWords {
                result.cut += 1
            } else {
                result.words.append(term)
                result.added += 1
                result.last = text
            }
        }
        return result
    }
}
