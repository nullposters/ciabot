import Foundation
import Testing

@testable import CIABotCore

@Suite struct DatabaseLocationTests {
    @Test func resolvesSQLitePaths() throws {
        let cases: [([String: String], String)] = [
            ([:], "./ciabot.db"),
            (["CIABOT_DB": " \t", "STATE_DIRECTORY": "/var/lib/bot/:/elsewhere"], "/var/lib/bot/ciabot.db"),
            (["STATE_DIRECTORY": ":/elsewhere"], "./ciabot.db"),
            (["STATE_DIRECTORY": ""], "./ciabot.db"),
            (["CIABOT_DB": " :memory: ", "STATE_DIRECTORY": "/elsewhere"], ":memory:"),
            (["CIABOT_DB": " /var/lib/my database.db ", "STATE_DIRECTORY": "/elsewhere"], "/var/lib/my database.db"),
            (["CIABOT_DB": "./data/postgres:copy.db"], "./data/postgres:copy.db"),
            (["CIABOT_DB": "ciabot:prod.db"], "ciabot:prod.db"),
            (["CIABOT_DB": "file:/var/lib/ciabot.db?mode=rw"], "file:/var/lib/ciabot.db?mode=rw"),
            (["CIABOT_DB": "file://localhost/var/lib/ciabot%23prod.db?mode=rwc"], "file://localhost/var/lib/ciabot%23prod.db?mode=rwc"),
            (["CIABOT_DB": "file:relative%3Fname.db?cache=private"], "file:relative%3Fname.db?cache=private"),
        ]
        for (environment, expected) in cases {
            let location = try DatabaseLocation(environment: environment)
            guard case .sqlite(let path) = location else {
                Issue.record("Expected a SQLite location")
                continue
            }
            #expect(path == expected)
        }
    }

    @Test(arguments: [
        "postgres://host/db", "PostgreSQL://host/db", "https://host/db", "mysql://host/db",
        "file://server/ciabot.db", "ciabot.db\0suffix",
    ])
    func rejectsInvalidCIABotDB(value: String) {
        #expect(throws: DatabaseLocation.ValidationError.invalidCIABotDB) {
            try DatabaseLocation(environment: ["CIABOT_DB": value])
        }
    }

    @Test(arguments: ["postgres", "postgresql", "PostgreSQL"])
    func postgresDefaults(scheme: String) throws {
        let connection = try parse("\(scheme)://bot@db.example/cia")
        #expect(connection.host == "db.example")
        #expect(connection.port == 5432)
        #expect(connection.username == "bot")
        #expect(connection.password == nil)
        #expect(connection.database == "cia")
        #expect(connection.sslMode == .verifyFull)
    }

    @Test func decodesUserInfoAndDatabaseOnce() throws {
        let connection = try parse("postgres://ops%40example:p%2540%2B%3A%2F@host/cia%20data%2F2026?sslmode=verify-full")
        #expect(connection.username == "ops@example")
        let passwordDecodedOnce = connection.password == "p%40+:/"
        #expect(passwordDecodedOnce)
        #expect(connection.database == "cia data/2026")
        #expect(connection.sslMode == .verifyFull)
    }

    @Test(arguments: [1, 5433, 65535])
    func explicitPort(port: Int) throws {
        let connection = try parse("postgresql://bot@[2001:db8::1]:\(port)/test?sslmode=verify-full")
        #expect(connection.host == "2001:db8::1")
        #expect(connection.port == port)
        #expect(connection.sslMode == .verifyFull)
    }

    @Test(arguments: ["localhost", "LOCALHOST.", "127.0.0.1", "127.15.1.2", "[::1]", "[0:0:0:0:0:0:0:1]"])
    func explicitLoopbackTLSOptOut(host: String) throws {
        let connection = try parse("postgres://bot@\(host)/test?sslmode=disable")
        #expect(connection.sslMode == .disable)
    }

    @Test func rejectsInvalidLocations() {
        let invalidURLs = [
            "postgres:/bot@host/database", "postgres:database", "postgres://bot@/database",
            "postgres://host/database", "postgres://@host/database", "postgres://:p@host/database",
            "postgres://bot@host", "postgres://bot@host/", "postgres://bot@host/one/two",
            "postgres://bot@host:/d", "postgres://bot@host:0/d", "postgres://bot@host:65536/d",
            "postgres://bot@host:-1/d", "postgres://bot@host:abc/d", "postgres://bot@host:99999999999999999999999/d",
            "postgres://bot@[invalid]/d", "postgres://bot@::1/d", "postgres://bot@[::1/d",
            "postgres://%Q0@host/d", "postgres://bot:bad%@host/d", "postgres://bot:%FF@host/d",
            "postgres://bot@ho%st/d", "postgres://bot@host/d%0", "postgres://bot@host/x%00y",
            "postgres://bot@host/d?sslmode=verify-full&sslmode=verify-full",
            "postgres://bot@host/d?sslmode=verify-full&unknown=x", "postgres://bot@host/d?options=x",
            "postgres://bot@host/d?sslmode", "postgres://bot@host/d#ignored",
            "postgres://bot@host/d?sslmode=disable", "postgres://bot@localhost.example/d?sslmode=disable",
            "postgres://bot@127.example/d?sslmode=disable", "postgres://bot@128.0.0.1/d?sslmode=disable",
            "postgres://bot@[2001:db8::1]/d?sslmode=disable", "postgres://bot@[::]/d?sslmode=disable",
            "mysql://bot@host/d", "file:///tmp/cia.db",
        ]
        for (index, value) in invalidURLs.enumerated() {
            #expect(throws: DatabaseLocation.ValidationError.invalidDatabaseLocation, "Invalid URL case \(index + 1)") {
                try PostgreSQLConnection(testURL: value)
            }
        }
    }

    @Test func diagnosticsRedactCredentials() throws {
        let secret = "dummy@pass/word"
        let escaped = "dummy%40pass%2Fword"
        let url = "postgres://bot:\(escaped)@host/d"
        let location = try DatabaseLocation(environment: ["DB_URL": "postgres://host", "DB_USERNAME": "bot", "DB_PASSWORD": secret, "DB_DBNAME": "d"])
        let connection = try parse(url)
        var output = [String(describing: location), String(reflecting: location),
                      String(describing: connection), String(reflecting: connection)]
        var debugDump = ""
        dump(location, to: &debugDump)
        dump(connection, to: &debugDump)
        output.append(debugDump)
        do {
            _ = try DatabaseLocation(environment: ["CIABOT_DB": url + "?unknown=x"])
            Issue.record("Expected an invalid database location")
        } catch {
            #expect(error.description.contains("CIABOT_DB"))
            output += [String(describing: error), String(reflecting: error), error.localizedDescription]
        }
        let redacted = output.allSatisfy { !$0.contains(secret) && !$0.contains(escaped) }
        #expect(redacted)
    }

    @Test func splitConfigurationPreservesRawCredentials() throws {
        let password = " p%40@:/ "
        let settings = ["DB_URL": "postgresql://[::1]:5433?sslmode=disable", "DB_USERNAME": "ops@example",
                        "DB_PASSWORD": password, "DB_DBNAME": "cia data", "CIABOT_DB": " postgresql "]
        guard case .postgresql(let connection) = try DatabaseLocation(environment: settings) else {
            Issue.record("Expected PostgreSQL")
            return
        }
        #expect(connection.host == "::1")
        #expect(connection.port == 5433)
        #expect(connection.username == "ops@example")
        #expect(connection.password == password)
        #expect(connection.database == "cia data")
        #expect(connection.sslMode == .disable)
        let required: [DatabaseLocation.PostgreSQLSetting] = [.url, .username, .password, .database]
        for field in required {
            var incomplete = settings
            incomplete[field.rawValue] = nil
            #expect(throws: DatabaseLocation.ValidationError.missingPostgreSQLSetting(field)) {
                try DatabaseLocation(environment: incomplete)
            }
            incomplete[field.rawValue] = ""
            #expect(throws: DatabaseLocation.ValidationError.missingPostgreSQLSetting(field)) {
                try DatabaseLocation(environment: incomplete)
            }
            incomplete[field.rawValue] = "dummy\0value"
            #expect(throws: DatabaseLocation.ValidationError.invalidPostgreSQLSetting(field)) {
                try DatabaseLocation(environment: incomplete)
            }
        }
    }

    @Test func rejectsMalformedPostgreSQLSettings() {
        let cases: [(String, DatabaseLocation.ValidationError)] = [
            ("postgres://user@host", .postgreSQLURLContainsCredentials),
            ("postgres://host/database", .postgreSQLURLContainsDatabase),
            ("postgres://host:", .invalidPostgreSQLURL),
            ("https://host", .invalidPostgreSQLURL),
            ("postgres://ho%st", .invalidPostgreSQLURL),
            ("postgres://host#ignored", .invalidPostgreSQLURL),
            ("postgres://host?sslmode=disable", .tlsDisabledForRemoteHost),
            ("postgres://host?unknown=x", .invalidPostgreSQLSSLMode),
            ("postgres://host?sslmode=require&sslmode=verify-full", .invalidPostgreSQLSSLMode),
        ]
        for (url, error) in cases {
            #expect(throws: error) {
                try DatabaseLocation(environment: [
                    "DB_URL": url, "DB_USERNAME": "bot", "DB_PASSWORD": "dummy", "DB_DBNAME": "cia",
                ])
            }
        }
    }

    @Test func explicitSQLitePathTakesPrecedenceOverPostgreSQLSettings() throws {
        let location = try DatabaseLocation(environment: [
            "CIABOT_DB": "/tmp/ciabot.db", "DB_URL": "postgresql://db.example", "DB_USERNAME": "bot",
            "DB_PASSWORD": "dummy", "DB_DBNAME": "cia",
        ])
        guard case .sqlite(let path) = location else {
            Issue.record("Expected SQLite")
            return
        }
        #expect(path == "/tmp/ciabot.db")
    }

    @Test func explicitPostgreSQLRequiresConnectionSettings() {
        #expect(throws: DatabaseLocation.ValidationError.missingPostgreSQLSetting(.url)) {
            try DatabaseLocation(environment: ["CIABOT_DB": "postgresql"])
        }
    }

    @Test func databaseCACertificatePreservesPEMLineBreaks() throws {
        let pem = "-----BEGIN CERTIFICATE-----\nplaceholder\n-----END CERTIFICATE-----"
        let location = try DatabaseLocation(environment: [
            "DB_URL": "postgresql://db.example", "DB_USERNAME": "bot", "DB_PASSWORD": "dummy",
            "DB_DBNAME": "cia", "DB_CACERT": pem,
        ])
        guard case .postgresql(let connection) = location else {
            Issue.record("Expected PostgreSQL")
            return
        }
        #expect(connection.caPEM == pem)
        #expect(connection.sslMode == .verifyFull)
    }

    @Test func requireModeUsesTLSForRemoteHosts() throws {
        let location = try DatabaseLocation(environment: [
            "DB_URL": "postgresql://db.example?sslmode=require",
            "DB_USERNAME": "bot", "DB_PASSWORD": "dummy", "DB_DBNAME": "cia",
        ])
        guard case .postgresql(let connection) = location else {
            Issue.record("Expected PostgreSQL")
            return
        }
        #expect(connection.sslMode == .require)
    }

    @Test func portEnvironmentOverridesURLAndDefaults() throws {
        let base = ["DB_URL": "postgresql://host", "DB_USERNAME": "bot", "DB_PASSWORD": "dummy", "DB_DBNAME": "cia"]
        func port(_ overrides: [String: String]) throws -> Int? {
            let environment = base.merging(overrides) { _, override in override }
            guard case .postgresql(let connection) = try DatabaseLocation(environment: environment) else { return nil }
            return connection.port
        }

        #expect(try port([:]) == 5432)
        #expect(try port(["DB_PORT": "6432"]) == 6432)
        #expect(try port(["DB_URL": "postgresql://host:5433", "DB_PORT": "6432"]) == 6432)
        #expect(try port(["DB_URL": "postgresql://host:5433", "DB_PORT": " "]) == 5433)
        for invalid in ["0", "65536", "+5432", "5432.0", "abc"] {
            #expect(throws: DatabaseLocation.ValidationError.invalidPostgreSQLPort) {
                try port(["DB_PORT": invalid])
            }
        }
        #expect(throws: DatabaseLocation.ValidationError.missingPostgreSQLSetting(.url)) {
            try DatabaseLocation(environment: ["DB_PORT": "6432"])
        }
    }

    private func parse(_ url: String) throws -> PostgreSQLConnection {
        try PostgreSQLConnection(testURL: url)
    }
}
