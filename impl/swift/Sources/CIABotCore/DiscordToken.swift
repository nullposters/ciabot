import Foundation

package enum DiscordToken {
    package static func load(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        envFile: String = ".env"
    ) throws -> String? {
        if let value = environment["DISCORD_TOKEN"] {
            let token = value.trimmingCharacters(in: .whitespacesAndNewlines)
            return token.isEmpty ? nil : token
        }

        let contents: String
        do {
            contents = try String(contentsOfFile: envFile, encoding: .utf8)
        } catch CocoaError.fileReadNoSuchFile {
            return nil
        }

        let assignment = #/^\h*(?:export\h+)?DISCORD_TOKEN\h*=\h*(?:"([^"]*)"|'([^']*)'|([^\s#'"]*))\h*(?:#.*)?$/#
        for line in contents.split(whereSeparator: \.isNewline) {
            if let match = line.wholeMatch(of: assignment) {
                let value = match.1 ?? match.2 ?? match.3
                let token = value?.trimmingCharacters(in: .whitespaces)
                return token?.isEmpty == false ? token : nil
            }
        }
        return nil
    }
}
