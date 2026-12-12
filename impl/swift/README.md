# CIABot Swift rewrite

The Swift implementation has completed all eight stages of the [base implementation plan](.codex/implementation-plan.md). CIABot uses DiscordBM to handle guild messages and slash commands. It redacts messages, fixes link previews, counts tallies and adds reactions. Guild settings and leaderboard counts persist in SQLite. The [shared behavior spec](../../spec/SPEC.md) defines the rules.

## Install on Discord

[Add CIABot to your server](https://discord.com/oauth2/authorize?client_id=1022130400472084535)

| Default install setting | Value |
| --- | --- |
| Scopes | `applications.commands`, `bot` |
| Permissions | Add Reactions, Attach Files, Embed Links, Manage Messages, Manage Webhooks, Read Message History, Send Messages, Use External Emojis, View Channels |

With the launch configuration below, run `/fbi status` to see the server's current settings, `/fbi-admin tally list` to see its tallies, and `/fbi leaderboard tally:js` to view the standings. For bot replies inside threads, also grant Send Messages in Threads.

## Message replays

CIABot posts the redacted text in a single webhook message with the original author's display name and avatar in the header. Replays disable mentions. In ordinary channels, a moderator moving the webhook between lookup and posting can expose the replay in the new channel. CIABot checks the returned channel and attempts to remove a misplaced replay. For threads, the request specifies the destination thread ID. [Discord webhook API](https://docs.discord.com/developers/resources/webhook#execute-webhook)

Before deleting the original, CIABot reads both messages in the source channel. If it cannot confirm the original is current and the replay is present with its expected text and attribution, it keeps the original. Discord processes the final reads and deletion as separate requests, so another edit or deletion can still occur between them. [Discord message API](https://docs.discord.com/developers/resources/message#delete-message)

## Run locally

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to exercise the nine base fixture files, SQLite tests and offline Discord adapter tests.

To run your own instance, enable Message Content Intent on your Discord test application and invite it to a test server with the scopes and permissions above. Set `CIABOT_DEV_GUILD_ID` to the test server ID for guild-only command registration. To keep the bot token in a private local file, create `impl/swift/.env` with these assignments and replace the placeholder with your test token.

```dotenv
DISCORD_TOKEN=your-bot-token
CIABOT_COMMAND_NAME=fbi
```

From `impl/swift`, have your shell export both assignments before it launches CIABot.

```sh
set -a
. ./.env
set +a
swift run ciabot
```

Debug builds (`swift run ciabot`) write one line to standard error for every incoming Discord gateway event, including control frames and decode failures. Each line includes the available opcode, dispatch name and sequence number. Release builds (`swift run -c release ciabot`) keep the usual production logging.

CIABot reads startup settings from the process environment. Omitting `CIABOT_COMMAND_NAME` uses `cia`. See [spec §2.1](../../spec/SPEC.md#21-environment-variables) for the optional settings and their defaults.
