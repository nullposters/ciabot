@testable import CIABotCore

/// Persists real changes, then simulates a lost response from the commit.
actor LostCommitResponseDatabase: StoreDatabase {
    private let database: SQLiteStoreDatabase
    private var writing = false
    private var transactionOpen = false
    private var loss: (writing: Bool, commitsToSkip: Int)?
    private(set) var writeCount = 0

    init() async throws {
        database = try await SQLiteStoreDatabase.open(path: ":memory:")
    }

    func loseResponse(writing: Bool, after commitsToSkip: Int = 0) {
        loss = (writing, commitsToSkip)
    }

    func query(_ sql: String, _ values: [StoreValue]) async throws -> [StoreRow] {
        try await database.query(sql, values)
    }

    func begin(writing: Bool) async throws {
        try await database.begin(writing: writing)
        self.writing = writing
        transactionOpen = true
        if writing { writeCount += 1 }
    }

    func commit() async throws {
        try await database.commit()
        transactionOpen = false
        guard let loss, loss.writing == writing else { return }
        if loss.commitsToSkip > 0 {
            self.loss = (writing, loss.commitsToSkip - 1)
            return
        }
        self.loss = nil
        throw PostgreSQLStoreError.uncertainCommit
    }

    func rollback() async throws {
        guard transactionOpen else { return }
        defer { transactionOpen = false }
        try await database.rollback()
    }

    func close() async throws {
        try await database.close()
    }
}
