# CIABot Swift rewrite

CIABot uses DiscordBM to handle guild messages and slash commands. It redacts messages, fixes previews, counts tallies, adds reactions, keeps opt-in dossiers and tracks RAADS-R scores on a server leaderboard. Guild configuration, counts and daily activity totals persist in SQLite. The [shared behavior spec](../../spec/SPEC.md) defines the rules.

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

## Deploy with Docker Compose

Run [Tools/deploy.sh](Tools/deploy.sh) from `impl/swift/` on your workstation. Both routes query the droplet for its Linux architecture, build the release with Swift 6.4.2 and the locked dependencies, and deploy over SSH. The image includes `yt-dlp` and SQLite. [Local topics](#optional-local-topics) require the encoder and model inside the container.

| Command | Build machine | How the image reaches the droplet |
| --- | --- | --- |
| `./Tools/deploy.sh local` | Local Docker engine | The workstation streams a Docker archive over SSH. The receiver verifies its SHA-256 before loading it. |
| `./Tools/deploy.sh cloud` | Docker Build Cloud | Buildx pushes to GHCR. The workstation sends the resulting manifest digest over SSH and the receiver pulls that exact image. |

### Prepare the droplet once

Enable Message Content Intent and invite the bot as described above. Use an Ubuntu 24.04 account with sudo and SSH access. From your workstation, replace `user@droplet` with your SSH destination. The following copies just the runtime files. Repeat the copy when these files change.

```sh
export CIABOT_HOST=user@droplet
ssh "$CIABOT_HOST" 'mkdir -p ciabot-swift/Tools'
scp compose.yaml compose.tailscale.yaml .env-example "$CIABOT_HOST:ciabot-swift/"
scp Tools/setup-server.sh Tools/update.sh Tools/exit-node.sh Tools/egress.nft Tools/ciabot-swift-egress.service "$CIABOT_HOST:ciabot-swift/Tools/"
ssh "$CIABOT_HOST"
```

On the droplet, run the first setup command to create a private `.env`. Enter `DISCORD_TOKEN` in that file. For bot-only exit routing, [configure the sidecar](#optional-tailscale-exit-node) before the second run.

```sh
cd ~/ciabot-swift
./Tools/setup-server.sh
nano .env
./Tools/setup-server.sh
exit
```

Setup installs Docker and Compose, configures outbound rules for `br-ciabot-swift`, and retires the earlier source-build cron job. It adds the deployment account to the Docker group if needed, which grants root-level host access. The next SSH login picks up the group. The bot runs as UID 10001 with a read-only root filesystem. The first deploy starts it. To upgrade an existing installation, copy the updated runtime files and rerun `./Tools/setup-server.sh` first.

The `ciabot-swift-compose.service` supervisor starts the stack only after Docker and `ciabot-swift-egress.service` start successfully. Docker's own restart policies are off for both containers. A firewall startup failure leaves the bot stopped and lets unrelated Docker workloads start. After correcting the policy, run `sudo systemctl start ciabot-swift-compose.service`. For maintenance, stop the supervisor before stopping containers. Docker startup also starts the supervisor, so disable it temporarily if maintenance includes a Docker restart.

The bridge firewall allows UDP and TCP port 53 to configured private resolvers. It uses the Docker daemon's `dns` list in `/etc/docker/daemon.json` when set. Otherwise it reads `/etc/resolv.conf` and the upstream list from systemd-resolved. The optional sidecar specifies its own public resolvers.

After a resolver change, run these commands from the droplet's runtime directory. Restart Docker if you changed its daemon DNS settings, scheduling downtime for other containers first. Recreate the owner of the network namespace and its dependents together. With the override active this includes both Tailscale and the bot. Without it, only the bot is recreated. Keep the named volumes.

```sh
sudo systemctl disable --now ciabot-swift-compose.service
docker compose down
sudo systemctl restart docker  # Only after a daemon DNS change.
sudo systemctl reload ciabot-swift-egress.service &&
  sudo systemctl enable --now ciabot-swift-compose.service
# Once docker compose ps shows a healthy bot, verify resolution inside it.
docker compose exec -T ciabot getent ahosts discord.com
```

Keep the production `.env` and `tailscale.key` on the droplet. The [build context](.dockerignore) excludes them, local databases and build caches. Compose gives the bot its environment at runtime. Anyone with Docker administration access can read that environment. The sidecar alone mounts `tailscale.key`. Keep registry credentials in the Docker credential store.

For an existing Compose installation, reuse the same project name and volume. For a host database, see [SQLite data and backups](#sqlite-data-and-backups) before your first deploy.

### Local build

Use a local Docker context backed by a Unix socket, with Buildx and `shasum` available. Run the following in the workstation shell where you set `CIABOT_HOST`.

```sh
./Tools/deploy.sh local
```

This path needs no registry account. Buildx loads the image into the selected local engine before `docker image save` creates the archive. Allow space for the local image and temporary space for one archive on each machine.

### Cloud build

Create a builder in Docker Build Cloud. On your workstation, install `jq` and replace the example Docker namespace, builder and lowercase GHCR owner below. Use the name printed by `docker buildx create` as `CIABOT_CLOUD_BUILDER`. [Docker Build Cloud setup](https://docs.docker.com/build-cloud/setup/)

```sh
docker login
docker buildx create --driver cloud my-docker-account/ciabot
export CIABOT_CLOUD_BUILDER=cloud-my-docker-account-ciabot
export CIABOT_IMAGE_REPO=ghcr.io/my-github-account/ciabot-swift
docker login ghcr.io -u my-github-account
```

At the GHCR prompt, use a classic GitHub token with `write:packages`. For a private package, also run `docker login ghcr.io -u my-github-account` on the droplet as the deployment account with a separate `read:packages` token and access to the package. [GHCR authentication](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry)

Start the cloud deployment from the same workstation shell.

```sh
./Tools/deploy.sh cloud
```

### Check or roll back a release

Both commands build the current working tree and tag the image with the Git revision, adding `-dirty` for local changes under `impl/swift/`. Append `--build-only` to load the image on your workstation and skip publication and deployment. This defaults to `linux/amd64`. For an ARM preview, run `CIABOT_PLATFORM=linux/arm64 ./Tools/deploy.sh local --build-only`. Set `SWIFT_JOBS` on the workstation to adjust compilation concurrency. Set `CIABOT_DEPLOY_DIR` if the runtime directory differs from `ciabot-swift` relative to the SSH user's home.

Each deploy activates the selected image as `ciabot-swift:current`. The image health check requires a readable SQLite guilds table and a successful Discord gateway handshake from this process. Heartbeat acknowledgments renew readiness. A failed check during deployment restores the prior image when available. For older images that lack a health check, Compose can only verify that the container started. On the droplet, check the containers and confirm the bot answers `/fbi status` in Discord.

```sh
cd ~/ciabot-swift
docker compose ps
docker compose logs --tail 50 ciabot
```

Run `./Tools/update.sh rollback` on the droplet to swap back to the previous image. The database stays on its current volume. After editing `.env`, run `sudo systemctl restart ciabot-swift-compose.service` to apply settings.

### SQLite data and backups

Compose always sets `CIABOT_DB=/data/ciabot.db`. The `ciabot-swift` project mounts the named volume `ciabot-swift_ciabot-data` at `/data`, keeping the database and its journal together across container replacements. Keep the same project name to reuse it. `docker compose down` preserves the volume. Adding `-v` deletes it.

To take a consistent backup while the bot runs, use a fresh filename and keep the file private.

```sh
(
  set -eu
  umask 077
  export_file=$(mktemp ./ciabot-backup.XXXXXXXX)
  trap 'rm -f "$export_file"' EXIT
  trap 'exit 1' HUP INT TERM
  docker compose exec -T ciabot sh -eu -c '
    snapshot=$(mktemp /tmp/ciabot.XXXXXXXX)
    trap "rm -f $snapshot" EXIT
    trap "exit 1" HUP INT TERM
    sqlite3 -bail -readonly "$CIABOT_DB" ".backup $snapshot"
    cat "$snapshot"
  ' > "$export_file"
  test -s "$export_file"
  ln "$export_file" ciabot-backup.db
)
```

For a first migration from a host database, run `sudo systemctl stop ciabot-swift-compose.service` on the droplet before staging the image. On the workstation, use the droplet's architecture and run the following once. The example uses the default runtime directory and an AMD64 droplet.

```sh
CIABOT_PLATFORM=linux/amd64 ./Tools/deploy.sh local --build-only
# Copy the exact tag printed by the build, including any -dirty suffix.
docker image tag ciabot-swift:REPLACE_WITH_BUILD_TAG ciabot-swift:current
docker image save ciabot-swift:current | ssh "$CIABOT_HOST" docker image load
```

On the droplet, stop the old bot and create a private snapshot with `umask 077 && sqlite3 -readonly /path/to/ciabot.db '.backup ciabot-backup.db'`. To restore a snapshot into a new or existing volume, run the following from the runtime directory. This replaces the volume's database only after checking the snapshot's integrity and the six core Swift tables. A full SQLite backup also preserves sync progress and duplicate detection. When restoring a backup from before sync support, Swift creates the extra tables at startup and starts at the current channel head. If validation fails, the original database is untouched. If the supervisor was stopped, start it again with `sudo systemctl start ciabot-swift-compose.service` when ready.

```sh
(
  set -eu
  test -s ciabot-backup.db
  sudo systemctl stop ciabot-swift-compose.service
  docker compose stop ciabot
  docker compose -f compose.yaml run --rm -T --no-deps --entrypoint sh ciabot -eu -c '
    snapshot=$(mktemp /tmp/ciabot.XXXXXXXX)
    trap "rm -f $snapshot" EXIT
    trap "exit 1" HUP INT TERM
    cat > "$snapshot"
    test -s "$snapshot"
    checks=$(sqlite3 -bail -readonly "$snapshot" "
      PRAGMA integrity_check;
      PRAGMA foreign_key_check;
      SELECT id, settings FROM guilds LIMIT 0;
      SELECT position, guild_id, name, definition, generation FROM tallies LIMIT 0;
      SELECT guild_id, tally_name, author_id, total, last_counted_at FROM tally_counts LIMIT 0;
      SELECT guild_id, user_id, enlisted, generation FROM dossier_people LIMIT 0;
      SELECT guild_id, user_id, day, totals FROM dossier_days LIMIT 0;
      SELECT guild_id, user_id, score FROM raads_scores LIMIT 0;
    ")
    test "$checks" = ok
    sqlite3 -bail "$CIABOT_DB" ".restore $snapshot"
  ' < ciabot-backup.db
  sudo systemctl start ciabot-swift-compose.service
)
```

### Optional Tailscale exit node

By default the bot connects directly. On Linux with `/dev/net/tun`, the [Compose override](compose.tailscale.yaml) gives the bot a shared network namespace with a dedicated Tailscale container. Only that container receives the TUN device, network administration capability and auth key. SSH, image builds, Git pulls and unrelated containers use the host's routing. If the host already uses an exit node, `sudo tailscale set --exit-node=` clears that selection. [Tailscale Docker guide](https://tailscale.com/blog/docker-tailscale-guide) · [Exit node settings](https://tailscale.com/docs/features/exit-nodes/use)

1. Choose an approved exit node that the new tailnet device can use. Save a non-ephemeral Tailscale auth key as the only line in `tailscale.key` beside `.env`. Set its permissions to `600`. Both files are ignored by Git and excluded from the image build.
2. Uncomment `COMPOSE_FILE=compose.yaml:compose.tailscale.yaml` and `TS_EXIT_NODE=100.101.102.103` in `.env`. Substitute the exit node's Tailscale IP. Leave both settings in place for future updates.
3. Deploy from the workstation or apply the change to an existing deployment with `sudo systemctl restart ciabot-swift-compose.service`.

Before Compose starts the bot, the [sidecar health check](Tools/exit-node.sh) installs IPv4 and IPv6 rules for bot UID 10001 in the shared namespace. They reject private, local and tailnet destinations before tunnel encryption, with an exception for Docker's DNS listener. Keep this UID in sync with the image. If the sidecar exits, the supervisor detects it within the next ten-second check cycle and recreates both containers so the bot joins the replacement namespace.

The sidecar uses Cloudflare (`1.1.1.1`) and Google (`8.8.8.8`) as DNS upstreams on both routes. Allow DNS to those servers on the droplet and exit network. Every ten seconds after the previous check finishes, the probe must resolve `discord.com` through a configured upstream and complete an HTTPS request through the tunnel. After three consecutive failed checks the bot uses the droplet's direct connection and public IP. This works at startup too. Discord may reconnect when the route changes.

During fallback, only the probe account keeps testing the tunnel. Two consecutive successes return the bot to the exit node. The sidecar keeps its Tailscale session and exit selection throughout. To check the active route, run `docker compose exec ciabot ip -4 route get 1.1.1.1`. Look for `dev tailscale0` for the exit node or `dev eth0` for direct access.

To change nodes, update `TS_EXIT_NODE` and run `sudo systemctl restart ciabot-swift-compose.service`. To return permanently to direct networking, stop the supervisor, run `docker compose down` with the override active, comment out both settings and run `sudo systemctl start ciabot-swift-compose.service`.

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

- For video replies, install [yt-dlp](https://github.com/yt-dlp/yt-dlp) on the bot host's `PATH` or set `CIABOT_YTDLP` to its absolute path. Use `off` to disable it. Set `/fbi-admin set embeds_mode:reply` and enable `upload` on the desired embed rule. Instagram and Facebook start with upload enabled. Reply mode leaves the original URL visible. The default replace mode never fetches videos, even if replacement fails.
- The bot follows up to three HTTPS redirects for Facebook shares and `fb.watch` links using recognized Facebook routes only. If a video is unavailable, the bot can still post the preview link or a cleaned short link. It skips echoing an unchanged short link.
- The fetcher streams the first video's single-file HTTPS MP4 into memory, with 30 seconds per post and a 20, 50 or 100 MiB cap at boost levels 0–1, 2 or 3. It keeps no video archive. A missing executable, unavailable video, unsupported format, missing Attach Files permission or failed upload leaves the fixed link in the reply. Tracking sticker cooldowns reset when the bot restarts.
- Video replies run separately from message processing. The bot handles up to two video replies at a time across servers, with one per server. While either limit is reached, further posts get fixed links immediately.

## Optional local topics

**MiniLM is enabled by default.** The bot looks for two local files at startup. Install them once for the account that runs the bot. CIABot never downloads model assets or sends messages to an inference service. Set `CIABOT_TOPIC_MODEL=off` to skip discovery and loading.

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

1. Create a server text channel. Deny View Channel to `@everyone`, restrict access to trusted participants, and grant each bot View Channel, Send Messages, Attach Files and Read Message History. Swift checks effective permissions on ready. In `roles` and `both` it also checks the expected server ID. If validation fails, correct the logged problem and restart. While sync is disabled, the bot handles messages locally.
2. Configure each participating bot with the same channel and a comma-separated list of every other participating bot’s **user ID**. Review who may send state before switching an observer to `both`. Swift trusts the same `CIABOT_SYNC_PEERS` list for both protocols. Go and Python also support a separate `CIABOT_SYNC_ROLE_PEERS` list for role announcements. A role claim changes the ownership log and grants no access to state.
3. Enable **Presence Intent** on each participating Discord application, alongside Message Content Intent. When state sync runs, each eligible bot computes the same winner from the message ID, itself when active, and its trusted peers present and Online in the guild at receipt. The winner handles all message effects, including reactions, redactions, links, tallies and dossier recording. Each bot still answers its own commands. A presence or connection change can briefly produce two winners or none. Source-message IDs prevent double credit for tallies and dossiers. If Discord refuses Presence Intent, Swift retries without it and treats peers as offline. An active Swift bot then handles every message it sees, while a passive one handles none.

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

On first activation each bot starts at the channel head and skips older state posts. Bring every participant online before the first push. **Choose the bot with the authoritative records**, then run its `/<name>-admin sync push` in the shared server (for example, `/fbi-admin sync push`). The command sends one complete snapshot, including dossiers. All participants, including the sender, apply it. Tallies and counts, dossiers and scores found only on a receiving peer are removed. The moderator receives a private reply. An oversized snapshot is refused in full. Startup never sends a snapshot automatically.

Use each bot’s moderator export with `data:true dossiers:true` to compare settings, counts, enlistments, activity totals and scores. With Swift passive, have the active peer handle a matching message and check that both tallies advance once. Stop Swift, make a change on a peer, then restart Swift and confirm its next export reflects the change.

With the same SQLite database, Swift resumes after the saved channel message and reads newer posts oldest first. A failed download or database write leaves that post eligible for retry. Failed ordinary sends are retained for retry while the process runs. Once the exports agree and restart catch-up works, set `CIABOT_SYNC_ACT=true` and restart Swift to join the election. An empty role claim can remain in place.
