import CIABotCore
import Foundation

@main
struct DatabaseMigration {
    static func main() async {
        let arguments = CommandLine.arguments.dropFirst()
        let usage = "Usage: ciabot-migrate SQLITE_PATH. Set DB_URL, DB_USERNAME, DB_PASSWORD and DB_DBNAME for the destination. DB_PORT is optional."
        if arguments.elementsEqual(["--help"]) {
            print(usage)
            return
        }
        guard arguments.count == 1, let path = arguments.first, !path.isEmpty, path != ":memory:" else {
            fail(usage)
        }
        do {
            let destination = try DatabaseLocation(environment: ProcessInfo.processInfo.environment)
            guard case .postgresql(let connection) = destination else { fail(usage) }
            let rows = try await SQLiteToPostgreSQL.copy(sourcePath: path, destination: connection)
            print("Migrated \(rows) rows to PostgreSQL.")
        } catch let error as DatabaseLocation.ValidationError {
            fail(error.description)
        } catch let error as SQLiteToPostgreSQL.Failure {
            fail(error.description)
        } catch {
            fail("Database migration failed.")
        }
    }

    private static func fail(_ message: String) -> Never {
        FileHandle.standardError.write(Data((message + "\n").utf8))
        exit(EXIT_FAILURE)
    }
}
