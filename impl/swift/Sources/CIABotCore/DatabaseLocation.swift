import Foundation

#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

package enum DatabaseLocation: Sendable, CustomStringConvertible, CustomReflectable {
    case sqlite(path: String)
    case postgresql(PostgreSQLConnection)

    package enum PostgreSQLSetting: String, Sendable {
        case url = "DB_URL"
        case username = "DB_USERNAME"
        case password = "DB_PASSWORD"
        case database = "DB_DBNAME"
    }

    package enum ValidationError: Error, Equatable, LocalizedError, CustomStringConvertible {
        case invalidCIABotDB
        case missingPostgreSQLSetting(PostgreSQLSetting)
        case invalidPostgreSQLSetting(PostgreSQLSetting)
        case invalidPostgreSQLURL
        case postgreSQLURLContainsCredentials
        case postgreSQLURLContainsDatabase
        case invalidPostgreSQLSSLMode
        case invalidPostgreSQLPort
        case tlsDisabledForRemoteHost
        case tlsDisabledWithCertificates(hasPEM: Bool, hasPath: Bool)
        case invalidDatabaseLocation

        package var description: String {
            switch self {
            case .invalidCIABotDB:
                "Set CIABOT_DB to a SQLite filename or to postgresql."
            case .missingPostgreSQLSetting(let setting):
                "Set \(setting.rawValue) to configure PostgreSQL."
            case .invalidPostgreSQLSetting(let setting):
                "\(setting.rawValue) must be a nonempty value without NUL characters."
            case .invalidPostgreSQLURL:
                "DB_URL must be a postgres:// or postgresql:// endpoint with a valid host and optional port, without a fragment."
            case .postgreSQLURLContainsCredentials:
                "Remove credentials from DB_URL and set DB_USERNAME and DB_PASSWORD separately."
            case .postgreSQLURLContainsDatabase:
                "Remove the database path from DB_URL and set DB_DBNAME separately."
            case .invalidPostgreSQLSSLMode:
                "The only supported DB_URL query option is a single sslmode of verify-full, require or disable."
            case .invalidPostgreSQLPort:
                "DB_PORT must be a whole number between 1 and 65535."
            case .tlsDisabledForRemoteHost:
                "DB_URL allows sslmode=disable only for loopback hosts."
            case .tlsDisabledWithCertificates(let hasPEM, let hasPath):
                [hasPEM ? "DB_CACERT" : nil, hasPath ? "DB_SSLROOTCERT" : nil].compactMap { $0 }.joined(separator: " and ")
                    + " cannot be used with sslmode=disable in DB_URL."
            case .invalidDatabaseLocation:
                "Set CIABOT_TEST_POSTGRES_URL to a valid PostgreSQL connection URL."
            }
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
            let filename = value.utf8
            guard !value.utf8.contains(0),
                  filename.starts(with: "file:".utf8) || value.prefixMatch(of: #/[A-Za-z][A-Za-z0-9+.\-]*:\/\//#) == nil else {
                throw .invalidCIABotDB
            }
            if filename.starts(with: "file://".utf8) {
                let authority = filename.dropFirst("file://".utf8.count).prefix { $0 != UInt8(ascii: "/") }
                guard authority.isEmpty || authority.elementsEqual("localhost".utf8) else { throw .invalidCIABotDB }
            }
            self = .sqlite(path: value)
            return
        }

        let required: [PostgreSQLSetting] = [.url, .username, .password, .database]
        let rawPort = environment["DB_PORT"]?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let caPath = environment["DB_SSLROOTCERT"].flatMap { $0.isEmpty ? nil : $0 }
        let caPEM = environment["DB_CACERT"].flatMap { $0.isEmpty ? nil : $0 }
        if selectsPostgreSQL || !rawPort.isEmpty || caPath != nil || caPEM != nil
            || required.contains(where: { !(environment[$0.rawValue] ?? "").isEmpty }) {
            let url = try Self.requiredValue(.url, in: environment)
            let components = try PostgreSQLConnection.parseEndpoint(url)
            guard components.percentEncodedUser == nil, components.percentEncodedPassword == nil else {
                throw .postgreSQLURLContainsCredentials
            }
            guard ["", "/"].contains(components.percentEncodedPath) else {
                throw .postgreSQLURLContainsDatabase
            }
            let username = try Self.requiredValue(.username, in: environment)
            let password = try Self.requiredValue(.password, in: environment)
            let database = try Self.requiredValue(.database, in: environment)
            let port: Int?
            if rawPort.isEmpty {
                port = nil
            } else {
                guard rawPort.utf8.allSatisfy({ (48...57).contains($0) }),
                      let value = Int(rawPort), (1...65535).contains(value) else {
                    throw .invalidPostgreSQLPort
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

    private static func requiredValue(_ setting: PostgreSQLSetting, in environment: [String: String])
        throws(ValidationError) -> String {
        guard let value = environment[setting.rawValue], !value.isEmpty else {
            throw .missingPostgreSQLSetting(setting)
        }
        guard !value.utf8.contains(0) else { throw .invalidPostgreSQLSetting(setting) }
        return value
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

    fileprivate static func parseEndpoint(_ url: String) throws(DatabaseLocation.ValidationError) -> URLComponents {
        guard let components = URLComponents(string: url, encodingInvalidCharacters: false),
              ["postgresql", "postgres"].contains(components.scheme?.lowercased() ?? ""),
              components.percentEncodedFragment == nil,
              let host = components.percentEncodedHost, !host.isEmpty else {
            throw .invalidPostgreSQLURL
        }
        return components
    }

    /// The opt-in integration suite uses a standalone connection URL.
    init(testURL: String) throws(DatabaseLocation.ValidationError) {
        do {
            let components = try Self.parseEndpoint(testURL)
            let database = components.percentEncodedPath.dropFirst()
            guard let user = components.percentEncodedUser, !user.isEmpty,
                  components.percentEncodedPath.hasPrefix("/"), !database.isEmpty, !database.contains("/") else {
                throw DatabaseLocation.ValidationError.invalidDatabaseLocation
            }
            let password = try components.percentEncodedPassword.map(Self.decode)
            try self.init(components, username: Self.decode(user), password: password,
                          database: Self.decode(String(database)))
        } catch {
            throw .invalidDatabaseLocation
        }
    }

    fileprivate init(
        _ components: URLComponents, username: String, password: String?, database: String, portOverride: Int? = nil, caPath: String? = nil, caPEM: String? = nil
    )
        throws(DatabaseLocation.ValidationError) {
        guard let encodedHost = components.percentEncodedHost,
              let hostRange = components.rangeOfHost, let pathRange = components.rangeOfPath else {
            throw .invalidPostgreSQLURL
        }
        self.username = username
        self.password = password
        self.database = database
        self.caPath = caPath
        self.caPEM = caPEM

        // Foundation can return nil for an empty or overflowing port. A colon
        // between host and path still requires a valid explicit port.
        if hostRange.upperBound != pathRange.lowerBound {
            guard let port = components.port, (1...65535).contains(port) else { throw .invalidPostgreSQLURL }
            self.port = portOverride ?? port
        } else {
            port = portOverride ?? 5432
        }

        let parsedHost = try Self.parseHost(encodedHost)
        host = parsedHost.name
        if let options = components.queryItems {
            guard options.count == 1, options[0].name == "sslmode" else { throw .invalidPostgreSQLSSLMode }
            switch options[0].value {
            case "verify-full": sslMode = .verifyFull
            case "require": sslMode = .require
            case "disable":
                if caPath != nil || caPEM != nil {
                    throw .tlsDisabledWithCertificates(hasPEM: caPEM != nil, hasPath: caPath != nil)
                }
                guard parsedHost.isLoopback else { throw .tlsDisabledForRemoteHost }
                sslMode = .disable
            default: throw .invalidPostgreSQLSSLMode
            }
        } else {
            sslMode = .verifyFull
        }
    }

    private static func decode(_ encoded: String) throws(DatabaseLocation.ValidationError) -> String {
        guard let value = encoded.removingPercentEncoding,
              !value.utf8.contains(0) else { throw .invalidPostgreSQLURL }
        return value
    }

    private static func parseHost(_ encoded: String) throws(DatabaseLocation.ValidationError)
        -> (name: String, isLoopback: Bool) {
        if encoded.hasPrefix("[") && encoded.hasSuffix("]") {
            let literal = String(encoded.dropFirst().dropLast())
            var address = in6_addr()
            guard inet_pton(AF_INET6, literal, &address) == 1 else { throw .invalidPostgreSQLURL }
            let isLoopback = withUnsafeBytes(of: address) {
                $0.dropLast().allSatisfy { $0 == 0 } && $0.last == 1
            }
            return (literal, isLoopback)
        }

        let host = try decode(encoded)
        guard host.wholeMatch(of: #/[\p{L}\p{N}._\-]+/#) != nil else { throw .invalidPostgreSQLURL }
        var ipv4 = in_addr()
        let isLoopback = ["localhost", "localhost."].contains(host.lowercased())
            || (inet_pton(AF_INET, host, &ipv4) == 1 && UInt32(bigEndian: ipv4.s_addr) >> 24 == 127)
        return (host, isLoopback)
    }
}
