import Foundation

#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

package enum DatabaseLocation: Sendable, CustomStringConvertible, CustomReflectable {
    case sqlite(path: String)
    case postgresql(PostgreSQLConnection)

    package enum ValidationError: Error, LocalizedError, CustomStringConvertible {
        case invalidDatabaseLocation

        package var description: String {
            "Set CIABOT_DB to a SQLite path or to postgresql. PostgreSQL requires DB_URL, DB_USERNAME, DB_PASSWORD and DB_DBNAME. DB_PORT is optional and must be between 1 and 65535."
        }

        package var errorDescription: String? { description }
    }

    package var description: String {
        switch self {
        case .sqlite: "SQLite"
        case .postgresql: "PostgreSQL"
        }
    }

    package var customMirror: Mirror { Mirror(self, children: [:]) }

    package init(environment: [String: String]) throws(ValidationError) {
        let value = environment["CIABOT_DB"]?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let selectsPostgreSQL = value == "postgresql"
        if !value.isEmpty && !selectsPostgreSQL {
            guard value.prefixMatch(of: #/[A-Za-z][A-Za-z0-9+.\-]*:/#) == nil else {
                throw .invalidDatabaseLocation
            }
            self = .sqlite(path: value)
            return
        }

        let keys = ["DB_URL", "DB_USERNAME", "DB_PASSWORD", "DB_DBNAME"]
        let rawPort = environment["DB_PORT"]?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let caPath = environment["DB_SSLROOTCERT"].flatMap { $0.isEmpty ? nil : $0 }
        let caPEM = environment["DB_CACERT"].flatMap { $0.isEmpty ? nil : $0 }
        if selectsPostgreSQL || !rawPort.isEmpty || caPath != nil || caPEM != nil
            || keys.contains(where: { !(environment[$0] ?? "").isEmpty }) {
            guard let url = environment["DB_URL"],
                  let components = URLComponents(string: url, encodingInvalidCharacters: false),
                  components.percentEncodedUser == nil, components.percentEncodedPassword == nil,
                  ["", "/"].contains(components.percentEncodedPath),
                  let username = environment["DB_USERNAME"], !username.isEmpty, !username.utf8.contains(0),
                  let password = environment["DB_PASSWORD"], !password.isEmpty, !password.utf8.contains(0),
                  let database = environment["DB_DBNAME"], !database.isEmpty, !database.utf8.contains(0) else {
                throw .invalidDatabaseLocation
            }
            let port: Int?
            if rawPort.isEmpty {
                port = nil
            } else {
                guard rawPort.utf8.allSatisfy({ (48...57).contains($0) }),
                      let value = Int(rawPort), (1...65535).contains(value) else {
                    throw .invalidDatabaseLocation
                }
                port = value
            }
            self = .postgresql(try PostgreSQLConnection(
                components, username: username, password: password, database: database, portOverride: port, caPath: caPath, caPEM: caPEM
            ))
            return
        }

        let firstDirectory = environment["STATE_DIRECTORY"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .split(separator: ":", maxSplits: 1, omittingEmptySubsequences: false).first
        if let firstDirectory, !firstDirectory.isEmpty {
            self = .sqlite(path: (String(firstDirectory) as NSString).appendingPathComponent("ciabot.db"))
        } else {
            self = .sqlite(path: "./ciabot.db")
        }
    }

}

package struct PostgreSQLConnection: Sendable, CustomStringConvertible, CustomReflectable {
    package enum SSLMode: Sendable {
        case verifyFull
        case require
        case disable
    }

    package let host: String
    package let port: Int
    package let username: String
    package let password: String?
    package let database: String
    package let sslMode: SSLMode
    let caPath: String?
    let caPEM: String?

    package var description: String { "PostgreSQL" }
    package var customMirror: Mirror { Mirror(self, children: [:]) }

    /// The opt-in integration suite uses a standalone connection URL.
    init(testURL: String) throws(DatabaseLocation.ValidationError) {
        guard let components = URLComponents(string: testURL, encodingInvalidCharacters: false),
              let user = components.percentEncodedUser, !user.isEmpty,
              components.percentEncodedPath.hasPrefix("/") else {
            throw .invalidDatabaseLocation
        }
        let database = components.percentEncodedPath.dropFirst()
        guard !database.isEmpty, !database.contains("/") else { throw .invalidDatabaseLocation }
        let password: String?
        if let encoded = components.percentEncodedPassword { password = try Self.decode(encoded) }
        else { password = nil }
        try self.init(components, username: Self.decode(user), password: password,
                      database: Self.decode(String(database)))
    }

    fileprivate init(
        _ components: URLComponents, username: String, password: String?, database: String, portOverride: Int? = nil, caPath: String? = nil, caPEM: String? = nil
    )
        throws(DatabaseLocation.ValidationError) {
        guard ["postgresql", "postgres"].contains(components.scheme?.lowercased() ?? ""),
              components.percentEncodedFragment == nil,
              let encodedHost = components.percentEncodedHost, !encodedHost.isEmpty,
              let hostRange = components.rangeOfHost, let pathRange = components.rangeOfPath else {
            throw .invalidDatabaseLocation
        }
        self.username = username
        self.password = password
        self.database = database
        self.caPath = caPath
        self.caPEM = caPEM

        // Foundation can return nil for an empty or overflowing port. A colon
        // between host and path still requires a valid explicit port.
        if hostRange.upperBound != pathRange.lowerBound {
            guard let port = components.port, (1...65535).contains(port) else { throw .invalidDatabaseLocation }
            self.port = portOverride ?? port
        } else {
            port = portOverride ?? 5432
        }

        let parsedHost = try Self.parseHost(encodedHost)
        host = parsedHost.name
        if let options = components.queryItems {
            guard options.count == 1, options[0].name == "sslmode" else { throw .invalidDatabaseLocation }
            switch options[0].value {
            case "verify-full": sslMode = .verifyFull
            case "require": sslMode = .require
            case "disable" where parsedHost.isLoopback && caPath == nil && caPEM == nil: sslMode = .disable
            default: throw .invalidDatabaseLocation
            }
        } else {
            sslMode = .verifyFull
        }
    }

    private static func decode(_ encoded: String) throws(DatabaseLocation.ValidationError) -> String {
        guard let value = encoded.removingPercentEncoding,
              !value.utf8.contains(0) else { throw .invalidDatabaseLocation }
        return value
    }

    private static func parseHost(_ encoded: String) throws(DatabaseLocation.ValidationError)
        -> (name: String, isLoopback: Bool) {
        if encoded.hasPrefix("[") && encoded.hasSuffix("]") {
            let literal = String(encoded.dropFirst().dropLast())
            var address = in6_addr()
            guard inet_pton(AF_INET6, literal, &address) == 1 else { throw .invalidDatabaseLocation }
            let isLoopback = withUnsafeBytes(of: address) {
                $0.dropLast().allSatisfy { $0 == 0 } && $0.last == 1
            }
            return (literal, isLoopback)
        }

        let host = try decode(encoded)
        guard host.wholeMatch(of: #/[\p{L}\p{N}._\-]+/#) != nil else { throw .invalidDatabaseLocation }
        var ipv4 = in_addr()
        let isLoopback = ["localhost", "localhost."].contains(host.lowercased())
            || (inet_pton(AF_INET, host, &ipv4) == 1 && UInt32(bigEndian: ipv4.s_addr) >> 24 == 127)
        return (host, isLoopback)
    }
}
