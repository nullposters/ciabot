# CIABot Swift rewrite

CIABot uses DiscordBM to handle guild messages and slash commands. It can replay censored messages through a channel webhook, fix link previews, and react to messages. Guild settings, tally counts and leaderboards persist in SQLite. The [behavior spec](../../spec/SPEC.md) defines the rules.

The [Swift implementation plan](.codex/implementation-plan.md) lists the stages, their prerequisites and the checks for each substage.

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to run the nine shared fixture files, SQLite tests and offline Discord adapter tests.

To run the bot, enable Message Content Intent on your Discord test application. Invite it to a test server with the bot and application command scopes and the [channel permissions in §7](../../spec/SPEC.md#7-discord-permissions-and-intents). Set `CIABOT_DEV_GUILD_ID` to the test server ID for guild-only command registration. To keep the bot token in a private local file, create `impl/swift/.env` with this assignment and replace the placeholder with your test token.

```dotenv
DISCORD_TOKEN=your-bot-token
```

From `impl/swift`, have your shell export the assignment before it launches CIABot.

```sh
set -a
. ./.env
set +a
swift run ciabot
```

CIABot reads startup settings from the process environment. See [spec §2.1](../../spec/SPEC.md#21-environment-variables) for the optional settings and their defaults.
