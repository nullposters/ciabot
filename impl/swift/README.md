# CIABot Swift rewrite

CIABot uses DiscordBM to handle guild messages and slash commands. It redacts messages, fixes previews, counts tallies, adds reactions and keeps opt-in dossiers. Guild configuration, counts and daily activity totals persist in SQLite. The [shared behavior spec](../../spec/SPEC.md) defines the rules.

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

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to exercise all 16 shared fixture files, SQLite tests and offline Discord adapter tests. On macOS with Command Line Tools, if Swift cannot find TestingMacros, use `swift test --force-resolved-versions -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing`.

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

Set `CIABOT_DB` to choose the SQLite path. Otherwise the bot uses the first `STATE_DIRECTORY` entry or the current directory. It requests Guilds, Guild Messages and Message Content. The administrator command defaults to Manage Messages and can be delegated in Discord's server integration settings.

## Message settings

- Add comma-separated triggers with `/fbi-admin words add-bulk`. The limit is 1,000 triggers. By default, messages without a trigger also have a 0.5% chance of a random cover-up. Set `/fbi-admin set random_chance:0` to turn this off.
- Use `/fbi-admin channels scope covers:everything` to extend a channel allow or deny list to all effects. The default scope covers only redaction. Use `/fbi-admin exclude add` to exclude a user or role from individual features. A missing role lookup withholds affected features until membership can be determined.
- For video replies, install [yt-dlp](https://github.com/yt-dlp/yt-dlp) on the bot host's `PATH` or set `CIABOT_YTDLP` to its absolute path. Use `off` to disable it. Set `/fbi-admin set embeds_mode:reply` and enable `upload` on the desired embed rule. Only Instagram starts with upload enabled. The default replace mode never fetches videos, even if replacement fails.
- The fetcher streams the first video's single-file HTTPS MP4 into memory, with 30 seconds per post and a 20, 50 or 100 MiB cap at boost levels 0–1, 2 or 3. It keeps no video archive. A missing executable, unavailable video, unsupported format, missing Attach Files permission or failed upload leaves the fixed link in the reply. Tracking sticker cooldowns reset when the bot restarts.

## Optional local topics

Provision a CPU build of [llama.cpp](https://github.com/ggml-org/llama.cpp) with the `llama-embedding` executable and an [all-MiniLM-L6-v2 GGUF](https://huggingface.co/second-state/All-MiniLM-L6-v2-Embedding-GGUF) containing its tokenizer. Set both paths in the environment before launching.

```dotenv
CIABOT_TOPIC_EXECUTABLE=/opt/llama.cpp/build/bin/llama-embedding
CIABOT_TOPIC_MODEL=/opt/models/all-MiniLM-L6-v2-ggml-model-f16.gguf
```

The bot probes the model at startup. It sends batches to the local process over standard input. If an input exceeds the encoder's token window, the bot retries the batch with at most 254 Unicode scalars per input. Check readiness with `/fbi status` and test an example with `/fbi-admin tally test`. Set `random_mode:keywords` under `/fbi-admin set` for keyword selection. When the model is off, loading or unavailable, the bot uses ordinary random words, counts tallies by words alone and skips interest scoring. It never processes earlier messages again. To exercise real inference in the test suite, set `CIABOT_TEST_TOPIC_EXECUTABLE` and `CIABOT_TEST_TOPIC_MODEL` to the same paths.

## Dossiers and transfers

Dossiers start disabled. Once a moderator enables them with `/fbi-admin set dossiers:true`, members can use `/fbi dossier enlist`. Anyone in the server can view an enlisted person's file. Replies are private unless the viewer selects `share:true`. The bot stores daily totals for today and the preceding 89 UTC days. It keeps no message text in a dossier. Use `/fbi dossier forget` to delete your file and stop recording, even if dossiers have since been disabled.

`/fbi-admin export` sends private TOML settings and tally definitions. Add `data:true` for JSON counts and pause state. `dossiers:true` also includes enlisted people's activity. Give that file only to the operator of the bot for this server.

Use `/fbi-admin import` for the settings file first (256 KiB maximum), then the data file (8 MiB maximum). Review each preview before confirming. A supplied tally list deletes omitted tallies and their counts. Data replaces only listed known tallies and listed people's files. The initiating moderator has ten minutes to confirm or cancel in the same server. Confirmation rechecks the latest saved state. Restarting the bot expires pending previews.
