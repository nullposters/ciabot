import CIABotCore
import DiscordBM
import Foundation

@main
struct CIABot {
    static func main() async {
        let token: String
        do {
            guard let configuredToken = try DiscordToken.load() else {
                FileHandle.standardError.write(Data("Set DISCORD_TOKEN in the environment or .env.\n".utf8))
                exit(EXIT_FAILURE)
            }
            token = configuredToken
        } catch {
            FileHandle.standardError.write(Data("Could not read .env in the working directory.\n".utf8))
            exit(EXIT_FAILURE)
        }

        let bot = await BotGatewayManager(
            token: token,
            intents: [.guilds, .guildMessages, .messageContent]
        )
        let events = await bot.events
        await bot.connect()
        for await _ in events {
            // Message and interaction handlers will be added as the spec is implemented.
        }
    }
}
