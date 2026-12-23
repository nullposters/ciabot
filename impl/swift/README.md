# CIABot Swift rewrite

CIABot uses DiscordBM to handle guild messages and slash commands. It redacts messages, fixes previews, counts tallies, adds reactions, keeps opt-in dossiers and tracks RAADS-R scores on a server leaderboard. Guild configuration, counts and daily activity totals persist in SQLite by default. [PostgreSQL](#postgresql) is available as an alternative. The [shared behavior spec](../../spec/SPEC.md) defines the rules.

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

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to exercise all 17 shared fixture files, SQLite tests and offline Discord adapter tests. On macOS with Command Line Tools, if Swift cannot find TestingMacros, use `swift test --force-resolved-versions -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing`.

To include the PostgreSQL tests, set `CIABOT_TEST_POSTGRES_URL` to a disposable database before running the suite. The tests create and drop isolated schemas. CI uses PostgreSQL 16 with a mixed-case login and tests both database probes in the built image.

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

An explicit SQLite path or `file:` URI in `CIABOT_DB` takes precedence over [PostgreSQL settings](#postgresql). With `CIABOT_DB` blank or absent, supplying any PostgreSQL setting selects PostgreSQL and incomplete settings fail startup. With neither configured, the bot stores `ciabot.db` in the first `STATE_DIRECTORY` entry or the current directory. The container sets `STATE_DIRECTORY=/data`, so its SQLite fallback is `/data/ciabot.db`. Set `CIABOT_DB=postgresql` to require PostgreSQL even if all connection settings are missing.

The bot requests Guilds, Guild Messages and Message Content. [Shared server sync](#shared-server-sync) also requests Presence Intent for message election. The administrator command defaults to Manage Messages and can be delegated in Discord's server integration settings.

### Back up local SQLite

Use a fresh backup filename in a private directory. Substitute the database path configured in `CIABOT_DB` if you set one.

```sh
umask 077
sqlite3 -bail -readonly ./ciabot.db '.backup ./ciabot-backup.db'
```

To recover, stop the local bot and point `CIABOT_DB` at a copy of the backup.

## Deploy to DigitalOcean App Platform

[Swift checks](../../.github/workflows/swift.yml) run automatically on pull requests that change `impl/swift/`, `spec/` or either Swift workflow. They use the `swift` environment with read-only repository access. They require no environment approval, create no deployment and have no access to `DOCR_TOKEN`.

The [Swift release workflow](../../.github/workflows/swift-release.yml) runs on pushes to `main` that change Swift code, build files or either Swift workflow. Changes limited to Markdown files or tests under `impl/swift` skip publication.

1. The checks, release precheck and image builds run automatically in `swift`. The checks read the bot's version with `ciabot --version`. Native Linux runners build and smoke-test the AMD64 and ARM64 images, including their version, database probes and bundled tools.
2. For a new version, the publish job waits for **@emilybelnavis** to approve the `swift-release` deployment. Only this environment holds `DOCR_TOKEN`. Keep administrator bypass disabled and rotate the registry read/write credential there before it expires.
3. The approved job loads the tested images, pushes them to DigitalOcean Container Registry and signs a provenance attestation for the combined image index. After verifying the attestation, it points `latest` at that index and publishes the GitHub release.

Set [`CIABot.version`](Sources/CIABot/CIABot.swift) before merging a new release. Use `X.Y.Z` for stable releases. The suffixes `-alpha`, `-beta` and `-rc` mark GitHub prereleases and can include a number, such as `-rc.1`. If the version is already published, the workflow still tests and builds both images, then skips approval and publication.

For example, version `1.0.0-beta.1` produces the Git tag and GitHub release title `swift-v1.0.0-beta.1`. The attached `ciabot-swift-v1.0.0-beta.1.json` records the source commit, the attested index digest and both platform digests.

| Tag on `registry.digitalocean.com/nullposters/ciabot-swift` | Image |
| --- | --- |
| `v-1.0.0-beta.1` | Both architectures for that version |
| `latest` or no tag | Latest approved version for the host architecture |
| `latest-amd64` | Linux AMD64 |
| `latest-arm64` | Linux ARM64 |

Create a single App Platform worker from the DigitalOcean Container Registry image. Select the `digest` from the release's JSON file and use the image's default command. Set `DISCORD_TOKEN` as an encrypted runtime variable and configure [PostgreSQL](#postgresql) for the worker. App Platform replaces the container filesystem on redeploy, so persistent bot data belongs in PostgreSQL. [Deploy from a container image](https://docs.digitalocean.com/products/app-platform/how-to/deploy-from-container-images/) · [App Platform storage](https://docs.digitalocean.com/products/app-platform/how-to/store-data/)

After deployment, check the worker logs and confirm that the bot answers `/fbi status` in Discord. The image includes the MiniLM model and encoder for [local topics](#optional-local-topics). It also ships with `yt-dlp`, with [video downloads](#video-replies) off by default.

## PostgreSQL

**Upgrading from `1.0.0-beta`?** [Back up PostgreSQL](#back-up-and-restore-postgresql) before starting `1.0.0-beta.1`. Startup upgrades the schema even with sync disabled. The previous beta requires a [restore for rollback](#storage-and-rollback).

Provision a dedicated database. As its administrator, run the following in `psql` and supply a unique password when prompted. The bot login owns the `ciabot` schema and can connect to the database. On startup, CIABot creates or upgrades its tables in that schema before connecting to Discord.

```sql
CREATE ROLE ciabot LOGIN;
\password ciabot
CREATE DATABASE ciabot;
REVOKE ALL ON DATABASE ciabot FROM PUBLIC;
GRANT CONNECT ON DATABASE ciabot TO ciabot;
\connect ciabot
CREATE SCHEMA ciabot AUTHORIZATION ciabot;
```

In the worker's runtime variables or a private local `.env`, set `CIABOT_DB=postgresql` and the four required connection variables. Store `DB_PASSWORD` as an encrypted runtime variable on App Platform. Use a `postgresql://` or `postgres://` endpoint in `DB_URL` with the host and optional TLS setting. Enter the username, password, and database name as literal values in their own variables. Set optional `DB_PORT` to a number from 1 to 65535. It takes precedence over a port in `DB_URL`. If neither specifies a port, the bot uses 5432. `sslmode=verify-full` is the default and checks the server certificate against the runtime's trusted roots and the URL hostname. `sslmode=require` also requires encryption and accepts the server certificate without verifying its identity. For a private CA with `verify-full`, set `DB_CACERT` to the complete PEM contents or set `DB_SSLROOTCERT` to the PEM file path. `DB_CACERT` takes precedence. To use `DB_CACERT` in a private `.env`, put the complete multiline PEM, including both certificate markers, in a single pair of single quotes. On App Platform, use `DB_CACERT` with the complete PEM when the database requires a private CA. You can also install the certificate in the bot's runtime trust store. On Ubuntu, place the `.crt` file under `/usr/local/share/ca-certificates` and run `update-ca-certificates` on the host or during the container image build. `sslmode=disable` is available only for explicit loopback development.

```dotenv
CIABOT_DB=postgresql
DB_URL='postgresql://db.example.com?sslmode=verify-full'
DB_PORT=5432
DB_USERNAME=ciabot
DB_PASSWORD='REPLACE_WITH_PASSWORD'
DB_DBNAME=ciabot
```

With `verify-full`, use a DNS name listed in the certificate's subject alternative names, or a literal IP address with a matching IP entry. A matching IP address alone cannot verify a DNS name.

After startup has initialized the schema, run `swift run ciabot --check-database --require-postgresql` locally with the database variables exported, or run `/opt/ciabot/ciabot --check-database --require-postgresql` in the worker console. The read-only probe checks access to `guilds` without a Discord token. The `--require-postgresql` flag rejects SQLite during both startup and health checks.

### Back up and restore PostgreSQL

Before upgrading an image that may migrate the schema, take a PostgreSQL backup. Use `pg_dump` and `pg_restore` versions compatible with your server. The following example uses a trusted CA bundle for the PostgreSQL command-line tools and prompts for passwords. Run the backup with a fresh filename in a private directory.

```sh
umask 077
PGSSLROOTCERT=/path/to/ca-bundle.pem pg_dump --password --format=custom \
  --schema=ciabot --file=ciabot-backup.dump \
  --dbname='host=db.example.com dbname=ciabot user=ciabot sslmode=verify-full'
```

To rehearse a restore, create an empty `ciabot_recovery` database and grant the bot login `CONNECT` following the setup above. The archive creates the schema and its objects. Restore as a database administrator who can set object ownership to the `ciabot` role.

```sh
PGSSLROOTCERT=/path/to/ca-bundle.pem pg_restore --password --single-transaction \
  --dbname='host=db.example.com dbname=ciabot_recovery user=db_admin sslmode=verify-full' \
  ciabot-backup.dump
```

Point the database probe and a test instance at the restored database before using a restore for recovery. Protect backups and exports since they can contain dossier activity and RAADS-R scores.

### Move individual guilds using portable files

Switching database engines selects an independent store. Use portable exports for a move between engines and native database backups for restoring the same engine. Before cutover, verify that the previous image can start against the PostgreSQL schema you plan to use. Rehearse startup, import and rollback with disposable data.

1. Schedule a maintenance window. Stop other bot instances, suspend message activity and automated writers in the affected servers, and drain queued work. Keep one source instance available for export. The bot's pause command only stops redaction.
2. Take a source backup and run `/fbi-admin export data:true dossiers:true` for each guild to include all portable activity. Save the private TOML settings and JSON data files. Imports accept up to 256 KiB of settings and 8 MiB of data per guild. Storage metadata such as tally and enlistment generations, schema versions and any sync cursors or deduplication records stays in the original database.
3. Stop the source bot and keep its database intact. Configure the destination process with the new database settings and start it. For each guild, use `/fbi-admin import` to confirm the settings first and the data second. Export from the destination and compare settings, tally counts, pause state, dossier activity and scores before resuming normal traffic.

Image rollback swaps binaries using the current database. To return to the source engine, stop writers and switch the configuration back to the preserved source database. Account for writes made after the cutover before returning service to that database.

## Message settings

- Add comma-separated triggers with `/fbi-admin words add-bulk`. The limit is 1,000 triggers. By default, messages without a trigger also have a 0.5% chance of a random cover-up. Set `/fbi-admin set random_chance:0` to turn this off.
- Use `/fbi-admin channels scope covers:everything` to extend a channel allow or deny list to all effects. The default scope covers only redaction. Use `/fbi-admin exclude add` to exclude a user or role from individual features. A missing role lookup withholds affected features until membership can be determined.
- Above 256 pending messages, the bot logs a warning and skips outgoing effects on the oldest waiting messages while processing eligible tallies and dossier totals in order. At 4,096 pending messages it logs and skips new messages, including their counts, until space opens. Commands, edits and deletions still reach the gateway handler.

## Link cleanup and Facebook previews

Swift defaults to `tracking_mode:clean`. With embed fixes enabled, it removes recognized tracking parameters from eligible HTTP and HTTPS links, even when the domain has no fixer. For example, `https://example.org/story?id=42&utm_source=chat#notes` becomes `https://example.org/story?id=42#notes`. Links without a fixer keep their original host, path and fragment. A link with no changes gets no cleanup reply.

- The [parameter list](Sources/CIABotCore/TrackingQuery.swift) includes `utm_*`, `fbclid`, `mibextid`, `igsh` and common advertising IDs. Short names are site-specific. For example, the bot removes `t` on X and keeps it on YouTube. It preserves the order, spelling and encoding of remaining fields. Opaque identifiers in paths and unrecognized query fields can still identify a share.
- An explicit `keep_query:true` rule preserves the original query. Code, spoilers, angle-bracket links, bypassed messages and embed exclusions retain their existing behavior. Use `/fbi-admin set embeds:false` to turn off both cleanup and preview fixes.
- To restore the previous behavior, use `/fbi-admin set tracking_mode:fake`. This limits processing to fixed links and randomizes their query values. The built-in Facebook fixer always uses selective cleanup so video and post IDs survive. Switch back with `/fbi-admin set tracking_mode:clean`.

The Swift default rule for Facebook sends public Reel, share, video and post links to [Facecot](https://facecot.com/), an independent preview service. For example, `https://www.facebook.com/watch/?v=123&mibextid=abc` becomes `https://facecot.com/watch/?v=123`. Other Facebook pages only receive tracking cleanup. Short `fb.watch` links keep their host.

Existing guilds with the original six default rules gain Facebook on load. Custom and empty lists stay as configured. To add the same rule manually, use `/fbi-admin embeds add site:facebook.com host:facecot.com upload:true`. Removing it also disables video fetching for short links unless a separate `fb.watch` rule exists.

### Video replies

The worker image sets `CIABOT_YTDLP=off`. Keep it off until the deployment enforces IPv4 and IPv6 egress restrictions for media requests and all extractor subprocesses. The restrictions must cover addresses returned by DNS and every redirect destination, blocking access to loopback, private and link-local services, including cloud metadata. Once those controls are in place, set `CIABOT_YTDLP=/usr/bin/yt-dlp` in the worker's runtime variables to opt in.

- For a local launch, install [yt-dlp](https://github.com/yt-dlp/yt-dlp) on the bot host's `PATH` or set `CIABOT_YTDLP` to its absolute path. Set `CIABOT_YTDLP=off` to disable downloads. To allow video replies in a server, use `/fbi-admin set embeds_mode:reply` and enable `upload` on the desired embed rule. Instagram and Facebook start with upload enabled. Reply mode leaves the original URL visible. The default replace mode never fetches videos, even if replacement fails.
- With video downloads off, Facecot previews and Facebook tracking cleanup still work. The bot skips fetching videos and resolving Facebook shares or `fb.watch` links. With downloads enabled, the bot follows up to three HTTPS redirects for those links, using recognized Facebook routes only. If a video is unavailable, the bot can still post the preview link or a cleaned short link. It skips echoing an unchanged short link.
- The fetcher streams the first video's single-file HTTPS MP4 into memory, with 30 seconds per post and a 20, 50 or 100 MiB cap at boost levels 0–1, 2 or 3. It keeps no video archive. A missing executable, unavailable video, unsupported format, missing Attach Files permission or failed upload leaves the fixed link in the reply. Tracking sticker cooldowns reset when the bot restarts.
- Video replies run separately from message processing. The bot handles up to two video replies at a time across servers, with one per server. While either limit is reached, further posts get fixed links immediately.

## Optional local topics

**MiniLM is enabled by default.** The release image bundles the CPU encoder and MiniLM GGUF under `/opt/ciabot` and sets both paths. For a local Swift launch, install the following files once for the account that runs the bot. CIABot keeps topic inference local. Set `CIABOT_TOPIC_MODEL=off` to skip discovery and loading.

| Asset | Default location |
| --- | --- |
| [llama.cpp](https://github.com/ggml-org/llama.cpp/releases/tag/b13171) CPU encoder | `~/.local/share/ciabot/bin/llama-embedding`, then `llama-embedding` on `PATH` |
| [MiniLM weights and tokenizer](https://huggingface.co/second-state/All-MiniLM-L6-v2-Embedding-GGUF/blob/main/all-MiniLM-L6-v2-ggml-model-f16.gguf) | `~/.local/share/ciabot/models/all-MiniLM-L6-v2-ggml-model-f16.gguf` |

If `XDG_DATA_HOME` is an absolute path, it replaces `~/.local/share` for both files. Only absolute directories on `PATH` are searched. No topic environment variables are needed with these defaults.

To reproduce the tested CPU build on another host, run the following from the [llama.cpp b13171 source directory](https://github.com/ggml-org/llama.cpp/tree/b13171) with CMake and a C++ compiler. Download the GGUF linked above into the same directory first. Its SHA-256 is `797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662`.

```sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
  -DGGML_METAL=OFF -DGGML_OPENMP=OFF -DLLAMA_OPENSSL=OFF -DLLAMA_BUILD_EXAMPLES=ON
cmake --build build --target llama-embedding --parallel 4
assets="${XDG_DATA_HOME:-$HOME/.local/share}/ciabot"
mkdir -p "$assets/bin" "$assets/models"
install -m 700 build/bin/llama-embedding "$assets/bin/"
install -m 600 all-MiniLM-L6-v2-ggml-model-f16.gguf "$assets/models/"
```

To use another installation, override either path independently with an absolute path. If a path is invalid, correct it and restart the bot to restore inference.

```dotenv
CIABOT_TOPIC_EXECUTABLE=/opt/llama.cpp/build/bin/llama-embedding
CIABOT_TOPIC_MODEL=/opt/models/all-MiniLM-L6-v2-ggml-model-f16.gguf
```

Restart the bot and check for `Topic model: ready` with `/fbi status`. Test an example with `/fbi-admin tally test`. Random redaction still defaults to ordinary words. Choose `random_mode:keywords` under `/fbi-admin set` for keyword selection.

The bot probes the model in the background and sends batches to the local process over standard input. If an input exceeds the encoder's token window, the bot retries with at most 254 Unicode scalars per input. When the model is off, loading or unavailable, the bot uses ordinary random words, counts tallies by words alone and skips interest scoring. It never processes earlier messages again.

To check the default installation offline, run `CIABOT_TEST_TOPICS=1 swift test --force-resolved-versions --filter realEmbeddings` from `impl/swift/`. For a custom test installation, set `CIABOT_TEST_TOPIC_EXECUTABLE` and `CIABOT_TEST_TOPIC_MODEL` to the corresponding paths.

## Dossiers and transfers

Dossiers start disabled. Once a moderator enables them with `/fbi-admin set dossiers:true`, members can use `/fbi dossier enlist`. Anyone in the server can view an enlisted person's file. Replies are private unless the viewer selects `share:true`. The bot stores daily totals for today and the preceding 89 UTC days. It keeps no message text in a dossier. Use `/fbi dossier forget` to delete your file and stop recording, even if dossiers have since been disabled.

`/fbi-admin export` sends private TOML settings and tally definitions. Add `data:true` for a JSON file with tally counts, pause state and every saved RAADS-R score. Both files reflect the same database snapshot. `dossiers:true` also includes enlisted people's activity. Give that file only to the operator of the bot for this server.

Use `/fbi-admin import` for the settings file first (256 KiB maximum), then the data file (8 MiB maximum). Review each preview before confirming. A supplied tally list deletes omitted tallies and their counts. The data file replaces counts for listed known tallies and updates only the dossiers and RAADS-R scores it lists. The initiating moderator has ten minutes to confirm or cancel in the original server and channel. Confirmation rechecks the moderator's access to the command and the latest saved state. If access cannot be verified, nothing is saved. Restarting the bot expires pending previews.

## RAADS-R scores

Save one self-reported total (0 to 240) per server with `/fbi raads set score:`. Anyone in the server can see your score on its leaderboard. Read your own score with `/fbi raads view` or remove it from the server with `/fbi raads forget`.

`/fbi raads leaderboard` ranks all saved scores in the server and shows the top 10. Higher scores appear first, with lower numeric user IDs first in a tie. Anyone can view the leaderboard, including members who have never saved a score. Every RAADS-R reply is visible only to the caller and never pings anyone.

The bot asks no questionnaire questions and offers no interpretation. Set `CIABOT_RAADS_URL` to an `https://` page where people can take the RAADS-R, and `/fbi raads take` links to it privately. Without it, `take` says no link is set up.

## Role handshake observer

Set `CIABOT_SYNC_ROLE_GUILD` to the shared server ID, `CIABOT_SYNC_CHANNEL` to its private text channel, and `CIABOT_SYNC_PEERS` to the other bot user IDs. Set `CIABOT_SYNC_ROLES=none` to announce an empty claim and log which peers own the video and dossier roles. With these four values and no explicit mode, Swift keeps the original observer behavior. It exchanges only `roles.json`, logs changes in role ownership and handles messages normally. Setting `CIABOT_SYNC_MODE=roles` selects the same behavior. [Role handshake protocol](../../spec/SPEC.md#137-role-handshake-startup-proof-of-concept)

## Shared server sync

State sync sends `sync.json` attachments to one Discord server. They contain settings and tally definitions, pause state, per-user counts and timestamps, enlisted users and their daily dossier totals, and saved RAADS-R scores. Bot tokens, webhook credentials and process configuration stay local. Each bot continues to use its own database for its other servers.

**Before upgrading**, check for old `CIABOT_SYNC_CHANNEL` and `CIABOT_SYNC_PEERS` entries. Those two values alone now enable state sharing. Remove them if this instance should remain unsynced.

| Swift `CIABOT_SYNC_MODE` | Required environment alongside channel and peers | Behavior in the shared server |
| --- | --- | --- |
| `roles` | Both `CIABOT_SYNC_ROLE_GUILD` and `CIABOT_SYNC_ROLES` | Role announcements and ordinary local message handling |
| `state` | Omit both role settings | State replication, moderator push and message election |
| `both` | Both role settings | Independent role announcements and state replication, moderator push and message election |

With the mode unset, the channel and peers alone select `state`, and a complete observer configuration selects `roles`. With all four settings absent, sync is off. Only an explicit `both` enables both protocols. Unknown modes, incomplete configurations and role settings with explicit `state` produce a startup error. `CIABOT_SYNC_ACT` controls election eligibility separately and defaults to `true`.

### Set up the peers

1. Create a server text channel. Deny View Channel to `@everyone`, restrict access to trusted participants, and grant each bot View Channel, Send Messages, Attach Files and Read Message History. Swift checks effective permissions on startup and reconnect. Channel, role and bot membership changes pause delivery until the check passes again. In `roles` and `both` it also checks the expected server ID. If validation fails, correct the logged problem and restart. While sync is disabled, the bot handles messages locally.
2. Configure each participating bot with the same channel and a comma-separated list of every other participating bot’s **user ID**. Review who may send state before switching an observer to `both`. Swift trusts the same `CIABOT_SYNC_PEERS` list for both protocols. Go and Python also support a separate `CIABOT_SYNC_ROLE_PEERS` list for role announcements. A role claim changes the ownership log and grants no access to state.
3. Enable **Presence Intent** on each participating Discord application, alongside Message Content Intent. When state sync runs, each eligible bot computes the same winner from the message ID, itself when active, and its trusted peers present and Online in the guild at receipt. The winner handles all message effects, including reactions, redactions, links, tallies and dossier recording. Each bot still answers its own commands. Swift checks online peers’ server membership every ten seconds. A presence, membership or connection change can briefly produce two winners or none. Source-message IDs prevent double credit for tallies and dossiers. If Discord refuses Presence Intent, Swift retries without it and treats peers as offline. An active Swift bot then handles every message it sees, while a passive one handles none.

### First push and passive rollout

Start Swift as a passive participant alongside an active peer. Uncomment these settings and replace the example IDs. `none` continues to announce an empty role claim. With `CIABOT_SYNC_ACT=false`, Swift advertises Idle and skips message effects while state sync runs. It still receives peer data, publishes changes made by commands and accepts authorized pushes.

```dotenv
# CIABOT_SYNC_MODE=both
# CIABOT_SYNC_CHANNEL=900000000000000101
# CIABOT_SYNC_PEERS=900000000000000201,900000000000000202
# CIABOT_SYNC_ROLE_GUILD=900000000000000301
# CIABOT_SYNC_ROLES=none
# CIABOT_SYNC_ACT=false
```

For a Go peer, set `CIABOT_DOSSIERS=enlist` before sharing dossiers. Go skips opt-in dossier events and refuses to push in `off` or `roster` mode. Roster dossiers stay local. Swift sends opt-in files even when a moderator has temporarily disabled recording.

When someone deletes a dossier and re-enlists before the next upload, Swift sends the deletion and new enlistment together. The new enlistment and its later `record` events carry an optional `generation` UUID. This lets Swift peers distinguish a message credited to the previous file from one recorded after re-enlistment. Peers that ignore this field can miss a credit if they recorded the same message before learning about the deletion. Compare exports after a rapid re-enlistment on mixed versions.

On first activation each bot starts at the channel head and skips older state posts. Bring every participant online before the first push and back up each database. **Choose the bot with the authoritative records**, then run its `/<name>-admin sync push` in the shared server (for example, `/fbi-admin sync push`). The command sends one complete snapshot, including dossiers. All participants, including the sender, apply it. Tallies and counts, dossiers and scores found only on a receiving peer are removed. The moderator receives a private reply after Swift reads back its snapshot. Edits made after the snapshot was captured go into a later upload. An oversized snapshot is refused in full. Startup never sends a snapshot automatically.

On Swift, run `/<name>-admin export data:true dossiers:true`. On Python and Go, run `/<name>-admin export data:true`. Replace `<name>` with each bot’s configured command name. Python includes dossiers automatically. Go includes them when `CIABOT_DOSSIERS=enlist`. Compare settings, counts and scores across peers, and compare enlistments and activity totals where both exports include dossiers. With Swift passive, have the active peer handle a matching message and check that both tallies advance once. Stop Swift, make a change on a peer, then restart Swift and confirm its next export reflects the change.

With the same SQLite or PostgreSQL database, Swift resumes after the saved channel message and reads newer posts oldest first. If Discord denies access to a referenced channel, Swift logs and skips each affected settings or state event. Other events in the same post still apply. A temporary lookup or download failure or a database write failure leaves the post eligible for retry. If an attachment returns HTTP 404 or 410, Swift logs the message ID, skips that attachment and continues. Compare exports after a skipped message.

Swift pauses uploads when the gateway disconnects and checks channel privacy again on reconnect. While replaying missed posts, Swift asks callers to retry sensitive reads and skips dossier recording for messages processed before catch-up finishes. Commands that change data can proceed once Swift can capture the changes. If someone deletes a score or dossier while Swift is sending the changes that precede a moderator snapshot, Swift cancels the unsent snapshot. Retry the push to capture current data. A deletion cannot retract an attachment already sent to Discord.

Failed ordinary sends retry in memory while the process runs. Swift reuses a per-batch nonce and checks channel history for a lost receipt before resending. After a prolonged outage, an uncertain upload waits for a successful receipt check to avoid repeating a reset. If a settings export exceeds 256 KiB or a single activity event exceeds 8 MiB, Swift logs and skips that event so other edits can still go out. Reduce the affected data, compare exports and use a moderator push to resync.

After a shutdown with unsent edits or an unconfirmed database commit, compare each bot’s export before choosing a source for another push. Once the exports agree and restart catch-up works, set `CIABOT_SYNC_ACT=true` and restart Swift to join the election. An empty role claim can remain in place.

### Storage and rollback

Use a separate database for each peer. A native backup preserves the channel position, source message IDs, replacement versions and the tally definitions and enlistments observed in channel order. If a pending settings edit delays creation of a tally, the database also keeps its incoming counts until the tally is installed or removed from the channel settings. Portable exports omit these records. A fresh database starts at the channel head.

**Back up PostgreSQL before starting this version**, including when sync is disabled. Startup adds the sync tables and indexes in a single migration from schema 2 to schema 3. The previous `1.0.0-beta` binary rejects newer schemas. To roll back to that binary, restore a pre-upgrade backup into a separate database and account for subsequent changes before switching over. See [PostgreSQL](#postgresql) for backup and restore steps.
