import Foundation
import Testing
@testable import CIABotCore

@Suite struct StoreContractTests {
    @Test(arguments: try StoreContract.scenarios())
    func sqlite(_ scenario: StoreContract.Scenario) async throws {
        let database = try TemporaryGuildDatabase()
        defer { try? FileManager.default.removeItem(at: database.directory) }
        try await scenario.run(StoreContract { try await GuildStore.open(settings: database.settings) })
    }
}
