import Foundation

package struct DossierCommandMember: Sendable {
    package let caller: UInt64
    package let subject: UInt64
    package let displayName: String
    package let roles: Set<UInt64>?

    package init(caller: UInt64, subject: UInt64, displayName: String, roles: Set<UInt64>?) {
        self.caller = caller
        self.subject = subject
        self.displayName = displayName
        self.roles = roles
    }
}

package enum DossierCommands {
    private static let inaccessible = "That dossier is unavailable."

    package static func handle(_ request: CommandRequest, member: DossierCommandMember?, store: GuildStore, now: Date,
                               model: TopicScoring, memberRoles: @Sendable (UInt64) async -> Set<UInt64>?) async throws -> CommandResponse {
        guard let member, member.caller != 0, member.subject == (request.user("agent") ?? member.caller) else {
            throw CommandInputError(inaccessible)
        }
        let guild = request.guildID
        if request.path == ["dossier", "forget"] {
            guard try await store.forget(for: guild, user: member.caller) else { throw CommandInputError("You have no dossier to delete.") }
            return .reply("Your dossier and all its activity have been deleted. Recording has stopped.", for: request)
        }
        var roles = member.roles
        if roles == nil {
            let settings = try await store.settings(for: guild)
            let relevant: Set<ExclusionFeature> = request.path.last == "view" ? [.dossiers, .tallies] : [.dossiers]
            if settings.dossiersEnabled, settings.exclusions.contains(where: { entry in
                if case .role = entry.target { return !entry.features.isDisjoint(with: relevant) }
                return false
            }) { roles = await memberRoles(member.subject) }
        }
        let resolved = roles
        if request.path == ["dossier", "enlist"] {
            let enlisted = try await store.enlist(for: guild, user: member.caller, at: now) { settings in
                permitted(.dossiers, subject: member.caller, roles: resolved, settings: settings)
            }
            guard enlisted else { throw CommandInputError("You cannot enlist here, or you already have a dossier.") }
            return .reply("""
                You’re enlisted. Your dossier keeps daily totals of messages, UTC hours, channels, people you reply to, redactions, messages scored for interests and interest counts. No message text is kept. Days older than 90 are deleted.
                Anyone in this server can read your file. Moderators can transfer it with the server to another bot account. Use `/\(request.commandName) dossier forget` to delete it and stop recording.
                """, for: request)
        }
        let settings = try await store.settings(for: guild)
        guard settings.dossiersEnabled, permitted(.dossiers, subject: member.subject, roles: roles, settings: settings),
              let snapshot = try await store.dossier(for: guild, user: member.subject, now: now) else {
            throw CommandInputError(inaccessible)
        }
        let top = permitted(.tallies, subject: member.subject, roles: roles, settings: settings)
            ? try await store.topTally(for: guild, user: member.subject) : nil
        let elapsed = max(0, now.timeIntervalSince(snapshot.enlistedAt) / 86_400)
        let days = Int(exactly: elapsed.rounded(.down)) ?? Int.max
        let report = DossierRenderer.render(userID: member.subject, displayName: member.displayName, daysEnlisted: days,
            days: Array(snapshot.days.values), interests: settings.dossierInterests, state: model.state, topTally: top)
        return .reply(report, for: request)
    }

    private static func permitted(_ feature: ExclusionFeature, subject: UInt64, roles: Set<UInt64>?, settings: GuildSettings) -> Bool {
        for entry in settings.exclusions where entry.features.contains(feature) {
            switch entry.target {
            case .user(subject): return false
            case .role(let role) where roles?.contains(role) != false: return false
            default: continue
            }
        }
        return true
    }
}
