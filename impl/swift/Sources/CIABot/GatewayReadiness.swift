import DiscordBM
import Foundation

/// DiscordBM can stop reconnecting without finishing its event stream. Only a live,
/// identified session can renew the deadline read by the container health check.
struct GatewayReadiness: Sendable {
    static let containerFile = URL(fileURLWithPath: "/tmp/ciabot-gateway-ready")

    private let file: URL
    private var heartbeatInterval: TimeInterval?
    private var established = false

    init(file: URL = Self.containerFile) throws {
        self.file = file
        try clear()
    }

    mutating func observe(_ event: Gateway.Event, now: Date = Date()) throws {
        switch event.opcode {
        case .hello:
            try clear()
            if case let .hello(hello) = event.data, hello.heartbeat_interval > 0 {
                heartbeatInterval = Double(hello.heartbeat_interval) / 1000
            }
            return
        case .reconnect, .invalidSession:
            try clear()
            return
        case .dispatch:
            switch event.data {
            case .ready, .resumed: established = true
            default: return
            }
        case .heartbeatAccepted:
            break
        default:
            return
        }
        guard established, let heartbeatInterval else { return }
        let deadline = Int64(now.timeIntervalSince1970 + 2 * heartbeatInterval)
        try Data(String(deadline).utf8).write(to: file, options: .atomic)
    }

    mutating func clear() throws {
        established = false
        heartbeatInterval = nil
        if unlink(file.path) != 0 && errno != ENOENT {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
    }
}
