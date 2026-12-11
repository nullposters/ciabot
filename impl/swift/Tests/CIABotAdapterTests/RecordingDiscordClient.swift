import DiscordBM
import Foundation
import Testing

/// The production adapter calls the same DiscordClient methods in tests as it does on the gateway.
actor RecordingDiscordClient: DiscordClient {
    struct Reply: Sendable {
        let status: Int
        let json: String?

        init(_ status: Int = 200, json: String? = nil) {
            self.status = status
            self.json = json
        }
    }

    struct Call: Sendable {
        enum Body: Sendable { case none, json, multipart }
        let request: DiscordHTTPRequest
        let body: Body
        let payload: Data?
        let files: [RawFile]

        func json<T>(as type: T.Type) throws -> T {
            let data = try #require(payload)
            return try #require(try JSONSerialization.jsonObject(with: data) as? T)
        }
    }

    nonisolated let appId: ApplicationSnowflake? = "100"
    private var replies: [Reply]
    private(set) var calls: [Call] = []

    init(_ replies: [Reply] = []) {
        self.replies = replies
    }

    func send(request: DiscordHTTPRequest) async throws -> DiscordHTTPResponse {
        try record(Call(request: request, body: .none, payload: nil, files: []))
    }

    func send<E: Sendable & Encodable & ValidatablePayload>(
        request: DiscordHTTPRequest, payload: E
    ) async throws -> DiscordHTTPResponse {
        try record(Call(request: request, body: .json, payload: encode(payload), files: []))
    }

    func sendMultipart<E: Sendable & MultipartEncodable & ValidatablePayload>(
        request: DiscordHTTPRequest, payload: E
    ) async throws -> DiscordHTTPResponse {
        try record(Call(
            request: request, body: .multipart, payload: encode(payload), files: payload.files ?? []
        ))
    }

    private func encode(_ payload: some Encodable & ValidatablePayload) throws -> Data {
        try #require(payload.validate().isEmpty, "DiscordBM rejected the payload before transmission")
        return try DiscordGlobalConfiguration.encoder.encode(payload)
    }

    private func record(_ call: Call) throws -> DiscordHTTPResponse {
        calls.append(call)
        // Unexpected requests fail the test even if the caller handles the error.
        _ = try #require(replies.first, "Received another Discord request after exhausting the scripted replies")
        let reply = replies.removeFirst()
        return DiscordHTTPResponse(
            host: "discord.invalid", status: .init(statusCode: reply.status), version: .http1_1,
            body: reply.json.map { .init(string: $0) }
        )
    }
}
