import Foundation

package struct Video: Sendable {
    package let bytes: Data
    package init(bytes: Data) { self.bytes = bytes }

    package static func limit(boostTier: Int) -> Int {
        (boostTier == 3 ? 100 : boostTier == 2 ? 50 : 20) << 20
    }
}

package protocol VideoFetcher: Sendable {
    func fetch(_ url: String, limit: Int) async throws -> Video
}
