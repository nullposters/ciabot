#if DEBUG
import DiscordBM
import Foundation
import Testing

@testable import CIABot

@Test("Debug gateway logs identify dispatches and control frames")
private func gatewayEventLines() throws {
    let dispatch = try JSONDecoder().decode(Gateway.Event.self, from: Data(
        #"{"op":0,"t":"INVITE_DELETE","s":27,"d":{"channel_id":"12","code":"private-invite"}}"#.utf8
    ))
    #expect(GatewayEventLog(dispatch).line == "[gateway] op=0[dispatch] event=INVITE_DELETE seq=27")
    #expect(GatewayEventLog(.init(opcode: .heartbeatAccepted)).line == "[gateway] op=11[heartbeatAccepted]")
}

@Test("Failed gateway frames log only available envelope metadata")
private func gatewayDecodeFailures() {
    let unknown = #"{"op":0,"s":28,"t":"NEW_EVENT","d":{"token":"private-token"}}"#
    #expect(GatewayEventLog.decodeFailure(Data(unknown.utf8)) == "[gateway] op=0[dispatch] event=NEW_EVENT seq=28 decode_failed")
    let badName = #"{"op":0,"t":"BAD\nforged line","d":null}"#
    #expect(GatewayEventLog.decodeFailure(Data(badName.utf8)) == "[gateway] op=0[dispatch] decode_failed")
    #expect(GatewayEventLog.decodeFailure(Data("invalid frame".utf8)) == "[gateway] decode_failed")
}
#endif
