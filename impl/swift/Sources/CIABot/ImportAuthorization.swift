import CIABotCore
import DiscordBM

/// Discord gates a slash command, but the confirmation button is a separate interaction.
/// Recheck its member and the live integration settings before writing the import.
struct ImportAuthorization: Sendable {
    let application: ApplicationSnowflake
    let command: CommandSnowflake
    let channel: ChannelSnowflake

    func check(_ click: Interaction, client: any DiscordClient) async throws {
        let denied = TransferError("Could not verify current import access. Nothing was saved. Start a new import if you still have access.")
        guard click.application_id == application,
              let guild = click.guild_id, let server = UInt64(guild.rawValue), server > 1,
              let member = click.member, let user = member.user?.id,
              let permissions = member.permissions,
              let current = click.channel, current.id == channel, let type = current.type else { throw denied }
        if permissions.contains(.administrator) { return }
        guard permissions.contains(.viewChannel), permissions.contains(.useApplicationCommands) else { throw denied }

        // Discord applies channel permissions to that channel's threads.
        let target: String
        if type == .publicThread || type == .privateThread || type == .announcementThread {
            guard let parent = current.parent_id else { throw denied }
            target = parent.rawValue
        } else {
            target = channel.rawValue
        }

        let records: [GuildApplicationCommandPermissions]
        do {
            records = try await client.listGuildApplicationCommandPermissions(appId: application, guildId: guild).decode()
        } catch { throw denied }
        guard records.allSatisfy({ $0.guild_id == guild && $0.application_id == application }) else { throw denied }
        let roles = Set(member.roles.map(\.rawValue))
        let app = Access(records.first { $0.id.rawValue == application.rawValue }, user: user.rawValue,
                         roles: roles, guild: server, channel: target)
        let admin = Access(records.first { $0.id.rawValue == command.rawValue }, user: user.rawValue,
                           roles: roles, guild: server, channel: target)

        // Channel and member restrictions are independent. Only an explicit command-level
        // member/role grant can delegate access beyond the command's Manage Messages default.
        // https://support-apps.discord.com/hc/en-us/articles/26501869403159-Command-Permissions
        guard admin.channel ?? app.channel ?? true,
              admin.member ?? ((app.member ?? true) && permissions.contains(.manageMessages)) else { throw denied }
    }

    private struct Access {
        let member, channel: Bool?

        init(_ record: GuildApplicationCommandPermissions?, user: String, roles: Set<String>, guild: UInt64, channel: String) {
            let rules = record?.permissions ?? []
            func permission(_ type: GuildApplicationCommandPermissions.Permission.Kind, _ id: String) -> Bool? {
                rules.first { $0.type == type && $0.id.rawValue == id }?.permission
            }
            let matching = rules.filter { $0.type == .role && roles.contains($0.id.rawValue) }
            let role: Bool? = matching.isEmpty ? nil : matching.contains(where: \.permission)
            member = permission(.user, user) ?? role ?? permission(.role, String(guild))
            self.channel = permission(.channel, channel) ?? permission(.channel, String(guild - 1))
        }
    }
}
