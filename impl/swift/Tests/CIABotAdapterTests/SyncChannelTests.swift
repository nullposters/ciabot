import DiscordBM
import Testing
@testable import CIABot

@Suite struct SyncChannelTests {
    private static let guild = #"""
        {"id":"2","name":"test","owner_id":"12","afk_timeout":60,"verification_level":0,
         "default_message_notifications":0,"explicit_content_filter":0,"emojis":[],"features":[],
         "mfa_level":0,"system_channel_flags":0,"premium_tier":0,"preferred_locale":"en-US",
         "nsfw_level":0,"nsfw":false,"premium_progress_bar_enabled":false,"roles":[{"id":"2","name":"@everyone",
         "permissions":"1024","color":0,"colors":{"primary_color":0},"hoist":false,"position":0,
         "managed":false,"mentionable":false,"flags":0}]}
        """#
    private static let member = #"{"roles":[],"flags":0,"user":{"id":"3","username":"bot","discriminator":"0","avatar":null}}"#
    private static func channel(denyEveryone: Bool, grant: UInt64 = 0) -> String {
        #"""
        {"id":"1","guild_id":"2","type":0,"permission_overwrites":[
          {"id":"2","type":0,"deny":"\#(denyEveryone ? 1024 : 0)","allow":"0"},
          {"id":"3","type":1,"deny":"0","allow":"\#(grant)"}
        ]}
        """#
    }

    @Test func scopeMustBePrivateAndUsable() async throws {
        let mismatched = RecordingDiscordClient([.init(200, json: Self.channel(denyEveryone: true))])
        await #expect(throws: SyncChannel.Failure.wrongGuild) {
            try await SyncChannel.validate(client: mismatched, channel: 1, bot: 3, expectedGuild: 9)
        }
        let visible = RecordingDiscordClient([.init(200, json: Self.channel(denyEveryone: false)), .init(200, json: Self.guild)])
        await #expect(throws: SyncChannel.Failure.publicChannel) {
            try await SyncChannel.validate(client: visible, channel: 1, bot: 3, expectedGuild: nil)
        }
        let required = StringBitField<Permission>([.viewChannel, .sendMessages, .attachFiles, .readMessageHistory])
        let denied = RecordingDiscordClient([.init(200, json: Self.channel(denyEveryone: true, grant: 1024)),
                                            .init(200, json: Self.guild), .init(200, json: Self.member)])
        await #expect(throws: SyncChannel.Failure.missingPermissions) {
            try await SyncChannel.validate(client: denied, channel: 1, bot: 3, expectedGuild: 2)
        }
        let allowed = RecordingDiscordClient([.init(200, json: Self.channel(denyEveryone: true, grant: UInt64(required.rawValue))),
                                             .init(200, json: Self.guild), .init(200, json: Self.member)])
        #expect(try await SyncChannel.validate(client: allowed, channel: 1, bot: 3, expectedGuild: nil) == 2)
        for client in [mismatched, visible, denied, allowed] {
            #expect(await client.calls.allSatisfy { $0.files.isEmpty })
        }
    }
}
