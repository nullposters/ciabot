import CIABotCore
import DiscordBM
import Foundation

@main
struct CIABot {
    static func main() async {
        let settings: StartupSettings
        do {
            settings = try StartupSettings(environment: ProcessInfo.processInfo.environment)
        } catch {
            FileHandle.standardError.write(Data("\(error.description)\n".utf8))
            exit(EXIT_FAILURE)
        }

        // DiscordBM 1.16.2 includes the interaction token in HTTP endpoint metadata, even on rate-limit warnings.
        let makeLogger = DiscordGlobalConfiguration.makeLogger
        DiscordGlobalConfiguration.makeLogger = { label in
            var logger = makeLogger(label)
            if label == "DefaultDiscordClient" { logger.logLevel = max(logger.logLevel, .error) }
            return logger
        }
        let bot = await BotGatewayManager(
            token: settings.token,
            intents: [.guilds, .guildMessages, .messageContent]
        )
        let events = await bot.events
        await bot.connect()
        for await _ in events {
            // Message and interaction handlers will be added as the spec is implemented.
        }
    }
}
