import CIABotCore
import DiscordBM
import Foundation
import Logging

@main
struct CIABot {
    static let version = "1.0.0-beta.1"

    static func main() async {
        let diagnostic: @Sendable (String) -> Void = { FileHandle.standardError.write(Data(($0 + "\n").utf8)) }
        let arguments = CommandLine.arguments
        if arguments.contains("--version") {
            print(version)
            return
        }
        let environment = ProcessInfo.processInfo.environment
        if let status = await databaseCheckExitCode(arguments: arguments, environment: environment, diagnostic: diagnostic) {
            exit(status)
        }

        let readiness: GatewayReadiness?
        do {
            readiness = arguments.contains("--gateway-healthcheck") ? try GatewayReadiness() : nil
        } catch {
            diagnostic("Could not reset the gateway health check file.")
            exit(EXIT_FAILURE)
        }
        let settings: StartupSettings
        do {
            settings = try StartupSettings(environment: environment)
        } catch {
            diagnostic(error.description)
            exit(EXIT_FAILURE)
        }
        if let message = databaseRequirementDiagnostic(for: settings.databaseLocation, arguments: arguments) {
            diagnostic(message)
            exit(EXIT_FAILURE)
        }
        let store: GuildStore
        do {
            store = try await GuildStore.open(settings: settings)
        } catch {
            diagnostic(GuildStore.startupDiagnostic(for: error))
            exit(EXIT_FAILURE)
        }

        // The HTTP client can include webhook and interaction tokens in endpoint metadata on warnings.
        let connection = settings.syncState != nil || settings.syncRoles != nil ? GatewayConnection() : nil
        let makeLogger = DiscordGlobalConfiguration.makeLogger
        DiscordGlobalConfiguration.makeLogger = { label in
            var logger = makeLogger(label)
            if label == "DefaultDiscordClient" { logger.logLevel = max(logger.logLevel, .error) }
            if label == "GatewayManager", let connection {
                logger.handler = MultiplexLogHandler([logger.handler, GatewayCloseMonitor(observe: connection.observe)])
            }
            return logger
        }
        func connectWithPresence(_ requested: Bool) async -> BotGatewayManager {
            await BotGatewayManager(
                // A 5xx response to a webhook POST is ambiguous. Repeating it can send a second replay.
                clientConfiguration: .init(retryPolicy: .init(statuses: [.tooManyRequests])),
                token: settings.token, presence: SyncPresence.advertised(settings.syncState),
                intents: SyncPresence.intents(requestPresence: requested)
            )
        }
        let bot = await connectWithPresence(settings.syncState != nil)
        guard let botID = bot.client.appId.flatMap({ UInt64($0.rawValue) }), botID != 0 else {
            diagnostic("Could not identify the bot application from DISCORD_TOKEN.")
            try? await store.close()
            exit(EXIT_FAILURE)
        }
        let topics = TopicScoring.local(environment: environment, diagnostic: diagnostic)
        let observer = settings.syncRoles.map {
            DiscordSyncRoles(client: bot.client, settings: $0, bot: botID, diagnostic: diagnostic)
        }
        let sync = DiscordSync(client: bot.client, store: store, settings: settings, bot: botID, handshake: { guild in
            observer.map { roles in Task { await roles.run(validatedGuild: guild) } }
        }, diagnostic: diagnostic)
        let commands = DiscordCommands(client: bot.client, settings: settings, store: store, topicModel: topics,
                                       syncPush: { try await sync.push(guild: $0, interactionCreatedAt: $1) }, diagnostic: diagnostic)
        do {
            try await commands.register()
        } catch {
            // The registration handler already reported a credential-free diagnostic.
            try? await store.close()
            exit(EXIT_FAILURE)
        }

        // Replays act on a particular version of a message. A delayed retry could delete a later edit.
        let replayWrites = await DefaultDiscordClient(token: settings.token, configuration: .init(retryPolicy: nil))
        let pipeline = GatewayEvents.makePipeline(
            client: bot.client, replayWrites: replayWrites, store: store, botUserID: botID, topicModel: topics, diagnostic: diagnostic
        )
        let gateway = GatewayEvents(client: bot.client, botID: botID, store: store, commands: commands,
                                    sync: sync, state: settings.syncState, diagnostic: diagnostic) {
            await pipeline.handle($0, settings: $1, eligibility: $2)
        }
        let expiry = Task {
            await store.runDossierPruning { _ in diagnostic("Daily dossier pruning failed.") }
        }
        var manager = bot
        var failed = false
        do {
            var denied = try await run(manager, gateway: gateway, readiness: readiness,
                                       connection: connection, diagnostic: diagnostic)
            if denied, settings.syncState != nil {
                // Discord's 4014 covers all privileged intents. Retry only once, dropping only
                // GuildPresences. Other fatal closes never trigger this recovery.
                await manager.disconnect()
                await gateway.presenceRefused()
                diagnostic("Discord refused a privileged intent. Enable Presence Intent to see online peers. Retrying without it.")
                manager = await connectWithPresence(false)
                denied = try await run(manager, gateway: gateway, readiness: readiness,
                                       connection: connection, diagnostic: diagnostic)
            }
            if denied {
                diagnostic("Discord refused a required intent. Check Message Content Intent before restarting.")
                failed = true
            }
        } catch {
            diagnostic("Could not process gateway state.")
            failed = true
        }
        expiry.cancel()
        await expiry.value
        await sync.shutdown()
        await manager.disconnect()
        do { try await store.close() }
        catch { diagnostic("Could not close the guild store."); failed = true }
        if failed { exit(EXIT_FAILURE) }
    }

    /// Monitor transport closures separately because DiscordBM keeps the event stream open.
    private static func run(_ bot: BotGatewayManager, gateway: GatewayEvents, readiness: GatewayReadiness?,
                            connection: GatewayConnection?, diagnostic: @escaping @Sendable (String) -> Void) async throws -> Bool {
        let incoming = await bot.events
        #if DEBUG
        let events = incoming.map { event in
            diagnostic(GatewayEventLog(event).line)
            return event
        }
        // DiscordBM delivers frames it cannot decode on a separate stream.
        let failures = await bot.eventFailures
        let failureLog = Task {
            for await (_, frame) in failures {
                diagnostic(GatewayEventLog.decodeFailure(Data(frame.readableBytesView)))
            }
        }
        defer { failureLog.cancel() }
        #else
        let events = incoming
        #endif
        connection?.watch(manager: bot.id)
        await bot.connect()
        return try await GatewayCloseMonitor.run(manager: bot.id, closes: connection?.closes,
                                                  disconnected: { await gateway.socketClosed() }) {
            try await gateway.run(events, readiness: readiness, connection: connection,
                                  requestPeerPresences: { await bot.requestGuildMembersChunk(payload: $0) })
        }
    }

    static func databaseCheckExitCode(
        arguments: [String], environment: [String: String], diagnostic: (String) -> Void,
        probe: (DatabaseLocation) async throws -> Void = GuildStore.probe(location:)
    ) async -> Int32? {
        guard arguments.contains("--check-database") else { return nil }
        do {
            let location = try DatabaseLocation(environment: environment)
            if let message = databaseRequirementDiagnostic(for: location, arguments: arguments) {
                diagnostic(message)
                return EXIT_FAILURE
            }
            try await probe(location)
            return EXIT_SUCCESS
        } catch let error as DatabaseLocation.ValidationError {
            diagnostic(error.description)
        } catch {
            diagnostic("The guild store health check failed.")
        }
        return EXIT_FAILURE
    }

    private static func databaseRequirementDiagnostic(for location: DatabaseLocation, arguments: [String]) -> String? {
        guard arguments.contains("--require-postgresql"), case .sqlite = location else { return nil }
        return "Set CIABOT_DB=postgresql and configure DB_URL, DB_USERNAME, DB_PASSWORD and DB_DBNAME for this deployment."
    }
}
