#if DEBUG
import DiscordBM
import Foundation

/// The gateway envelope identifies the event without printing message content or interaction tokens.
struct GatewayEventLog: Decodable {
    private let opcode: Gateway.Opcode
    private let eventName: String?
    private let sequence: Int?

    private enum CodingKeys: String, CodingKey {
        case opcode = "op", eventName = "t", sequence = "s"
    }

    init(_ event: Gateway.Event) {
        opcode = event.opcode
        eventName = event.type
        sequence = event.sequenceNumber
    }

    var line: String {
        var result = "[gateway] op=\(opcode.description)"
        if opcode == .dispatch, let eventName, eventName.wholeMatch(of: #/[A-Z][A-Z0-9_]{0,95}/#) != nil {
            result += " event=\(eventName)"
        }
        if let sequence { result += " seq=\(sequence)" }
        return result
    }

    static func decodeFailure(_ frame: Data) -> String {
        let envelope = try? JSONDecoder().decode(Self.self, from: frame)
        return (envelope?.line ?? "[gateway]") + " decode_failed"
    }
}
#endif
