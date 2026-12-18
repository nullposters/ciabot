import PostgresNIO
import Testing

@testable import CIABotCore

@Test(arguments: [true, false])
func postgresQuerySubmissionChecksLivenessInTheWriteTurn(disconnectBeforeCheck: Bool) throws {
    let loop = EmbeddedEventLoop()
    let isOpen = NIOLoopBoundBox(true, eventLoop: loop)
    if disconnectBeforeCheck {
        loop.execute { isOpen.value = false }
    }
    let future = PostgreSQLDatabase.submitQuery(on: loop, isOpen: {
        // A disconnect queued after the check must run after the write is submitted.
        loop.execute { isOpen.value = false }
        return isOpen.value
    }, onTimeout: {
        Issue.record("The liveness check should not require the deadline.")
    }) {
        #expect(isOpen.value)
        return loop.makeSucceededFuture(42)
    }
    let result = NIOLoopBoundBox<Result<Int, any Error>?>(nil, eventLoop: loop)
    future.whenComplete { result.value = $0 }
    loop.run()
    loop.advanceTime(by: .seconds(20))

    let completion = try #require(result.value)
    if disconnectBeforeCheck {
        #expect(throws: PostgreSQLStoreError.connection) { try completion.get() }
    } else {
        #expect(try completion.get() == 42)
    }
}

@Test func postgresQueryDeadlineCompletesWithoutADriverResult() throws {
    let loop = EmbeddedEventLoop()
    let driver = loop.makePromise(of: Int.self)
    let closeCount = NIOLoopBoundBox(0, eventLoop: loop)
    let results = NIOLoopBoundBox<[Result<Int, any Error>]>([], eventLoop: loop)
    let future = PostgreSQLDatabase.submitQuery(on: loop, isOpen: { true }, onTimeout: {
        closeCount.value += 1
    }) { driver.futureResult }
    future.whenComplete { results.value.append($0) }
    loop.advanceTime(by: .seconds(19))
    #expect(results.value.isEmpty)
    #expect(closeCount.value == 0)

    loop.advanceTime(by: .seconds(1))
    let resultAtDeadline = results.value.first
    #expect(closeCount.value == 1)

    // A late acknowledgement cannot change the returned outcome or close the connection again.
    driver.succeed(42)
    #expect(results.value.count == 1)
    #expect(closeCount.value == 1)
    let completion = try #require(resultAtDeadline)
    #expect(throws: PostgreSQLDatabase.QueryDeadlineExceeded.self) { try completion.get() }
}
