package enum ChannelsCover: String, Codable, Sendable {
    case redaction, everything
}

package enum ExclusionFeature: String, Codable, CaseIterable, Sendable {
    case redaction, tallies, embeds, reactions, dossiers
}

package enum ExclusionTarget: Hashable, Sendable {
    case user(UInt64), role(UInt64)

    package var id: UInt64 {
        switch self { case .user(let id), .role(let id): id }
    }
}

package struct Exclusion: Codable, Equatable, Sendable {
    package let target: ExclusionTarget
    package var features: Set<ExclusionFeature>

    package init(target: ExclusionTarget, features: Set<ExclusionFeature>) {
        self.target = target
        self.features = features
    }

    private enum CodingKeys: CodingKey { case user, role, features }

    package init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        let isUser = fields.contains(.user)
        guard isUser != fields.contains(.role) else {
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath,
                debugDescription: "Choose one exclusion target."))
        }
        let key: CodingKeys = isUser ? .user : .role
        let text = try fields.decode(String.self, forKey: key)
        guard text.utf8.allSatisfy({ (48...57).contains($0) }), let id = UInt64(text) else {
            throw DecodingError.dataCorruptedError(forKey: key, in: fields, debugDescription: "Invalid ID.")
        }
        target = isUser ? .user(id) : .role(id)
        features = try fields.decode(Set<ExclusionFeature>.self, forKey: .features)
    }

    package func encode(to encoder: Encoder) throws {
        var fields = encoder.container(keyedBy: CodingKeys.self)
        switch target {
        case .user(let id): try fields.encode(String(id), forKey: .user)
        case .role(let id): try fields.encode(String(id), forKey: .role)
        }
        try fields.encode(ExclusionFeature.allCases.filter(features.contains), forKey: .features)
    }
}

extension GuildSettings {
    package func excludedFeatures(author: UInt64, roles: Set<UInt64>) -> Set<ExclusionFeature> {
        var result = Set<ExclusionFeature>()
        for entry in exclusions {
            switch entry.target {
            case .user(author): result.formUnion(entry.features)
            case .role(let role) where roles.contains(role): result.formUnion(entry.features)
            default: continue
            }
        }
        return result
    }

    func exclusionProblems(guildID: UInt64?) -> [String] {
        var problems = [String]()
        if exclusions.count > 500 { problems.append("At most 500 exclusions are allowed.") }
        var seen = Set<ExclusionTarget>()
        for (index, entry) in exclusions.enumerated() {
            let label = "Exclusion \(index + 1)"
            if entry.target.id == 0 || entry.target.id == guildID { problems.append("\(label) has an invalid target ID.") }
            if !seen.insert(entry.target).inserted { problems.append("\(label) repeats a target.") }
            if entry.features.isEmpty { problems.append("\(label) needs at least one feature.") }
        }
        return problems
    }
}
