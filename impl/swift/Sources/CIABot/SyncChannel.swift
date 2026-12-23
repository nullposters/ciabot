import DiscordBM

enum SyncChannel {
    enum Failure: Error, CustomStringConvertible {
        case unavailable, notGuildText, wrongGuild, missingGuild, publicChannel, notMember, missingPermissions

        var description: String {
            switch self {
            case .unavailable: "Could not read the configured sync channel."
            case .notGuildText: "The sync channel must be a server text channel."
            case .wrongGuild: "The sync channel belongs to a different server."
            case .missingGuild: "Could not verify the sync server and its roles."
            case .publicChannel: "The @everyone role can view the sync channel."
            case .notMember: "Could not verify the bot's membership in the sync server."
            case .missingPermissions: "The bot needs View Channel, Send Messages, Attach Files and Read Message History."
            }
        }
    }

    static func validate(client: any DiscordClient, channel: UInt64, bot: UInt64, expectedGuild: UInt64?,
                         onGuild: (@Sendable (UInt64) async -> Void)? = nil) async throws(Failure) -> UInt64 {
        let channelID = ChannelSnowflake(String(channel))
        guard let target = try? await client.getChannel(id: channelID).decode() else { throw Failure.unavailable }
        guard target.id == channelID, target.type == .guildText, let guild = target.guild_id,
              let guildID = UInt64(guild.rawValue), guildID > 0 else { throw Failure.notGuildText }
        guard expectedGuild == nil || expectedGuild == guildID else { throw Failure.wrongGuild }
        await onGuild?(guildID)
        guard let details = try? await client.getGuild(id: guild).decode(), details.id == guild else { throw Failure.missingGuild }
        var roles: [RoleSnowflake: StringBitField<Permission>] = [:]
        for role in details.roles {
            guard roles.updateValue(role.permissions, forKey: role.id) == nil else { throw Failure.missingGuild }
        }
        let everyoneID = RoleSnowflake(guild)
        let overwrites = target.permission_overwrites ?? []
        guard var everyone = roles[everyoneID] else { throw Failure.missingGuild }
        if everyone.contains(.administrator) { throw Failure.publicChannel }
        if let overwrite = overwrites.first(where: { $0.type == .role && $0.id == everyoneID }) {
            everyone.subtract(overwrite.deny)
            everyone.formUnion(overwrite.allow)
        }
        guard !everyone.contains(.viewChannel) else { throw Failure.publicChannel }

        let selfID = UserSnowflake(String(bot))
        guard let member = try? await client.getGuildMember(guildId: guild, userId: selfID).decode(),
              (member.user?.id ?? selfID) == selfID else { throw Failure.notMember }
        let (bits, administrator) = GatewayEvents.permissionBits(
            guild: guild, owner: details.owner_id, bot: selfID, botRoles: Set(member.roles),
            roles: roles, overwrites: overwrites
        )
        let required: [Permission] = [.viewChannel, .sendMessages, .attachFiles, .readMessageHistory]
        guard administrator || required.allSatisfy({ bits.contains($0) }) else { throw Failure.missingPermissions }
        return guildID
    }
}
