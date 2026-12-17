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

Setup installs Docker and Compose, configures outbound rules for `br-ciabot-swift`, and retires the earlier source-build cron job. It adds the deployment account to the Docker group if needed, which grants root-level host access. The next SSH login picks up the group. The bot runs as UID 10001 with a read-only root filesystem. The first deploy starts it.

The firewall allows DNS on UDP and TCP port 53 to configured private resolvers during direct operation and exit-node fallback. It uses the Docker daemon's `dns` list in `/etc/docker/daemon.json` when set. Otherwise it reads `/etc/resolv.conf` and the upstream list from systemd-resolved. After a resolver change, run `sudo systemctl reload ciabot-swift-egress.service`. To upgrade an existing installation, copy the updated runtime files and rerun `./Tools/setup-server.sh` first.

Keep the production `.env` and `tailscale.key` on the droplet. The [build context](.dockerignore) excludes them, local databases and build caches. Compose gives the bot its environment at runtime. Anyone with Docker administration access can read that environment. The sidecar alone mounts `tailscale.key`. Keep registry credentials in the Docker credential store.

For an existing Compose installation, reuse the same project name and volume. For a host database, see [SQLite data and backups](#sqlite-data-and-backups) before your first deploy.

### Local build

Use a local Docker context backed by a Unix socket, with Buildx and `shasum` available. Run the following in the workstation shell where you set `CIABOT_HOST`.

```sh
./Tools/deploy.sh local
```

This path needs no registry account. The workstation and droplet each use temporary space for one image archive.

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

Each deploy immediately activates the selected image as `ciabot-swift:current`. Compose checks the SQLite guilds table. A failed health check triggers a restart with the prior image when available. On the droplet, check the containers and confirm the bot answers `/fbi status` in Discord.

```sh
cd ~/ciabot-swift
docker compose ps
docker compose logs --tail 50 ciabot
```

Run `./Tools/update.sh rollback` on the droplet to swap back to the previous image. The database stays on its current volume. After editing `.env`, run `docker compose up --no-build --wait` to apply settings.

### SQLite data and backups

Compose always sets `CIABOT_DB=/data/ciabot.db`. The `ciabot-swift` project mounts the named volume `ciabot-swift_ciabot-data` at `/data`, keeping the database and its journal together across container replacements. Keep the same project name to reuse it. `docker compose down` preserves the volume. Adding `-v` deletes it.

To take a consistent backup while the bot runs, use a fresh filename and keep the file private.

```sh
umask 077
docker compose exec -T ciabot sh -c 'sqlite3 "$CIABOT_DB" ".backup /tmp/backup.db" && cat /tmp/backup.db' > ciabot-backup.db
```

For a first migration from a host database, stage an image before starting the new bot. On the workstation, use the droplet's architecture and run the following once. The example uses the default runtime directory and an AMD64 droplet.

```sh
CIABOT_PLATFORM=linux/amd64 ./Tools/deploy.sh local --build-only
# Copy the exact tag printed by the build, including any -dirty suffix.
docker image tag ciabot-swift:REPLACE_WITH_BUILD_TAG ciabot-swift:current
docker image save ciabot-swift:current | ssh "$CIABOT_HOST" docker image load
```

On the droplet, stop the old bot and create a private snapshot with `sqlite3 /path/to/ciabot.db '.backup ciabot-backup.db'`. To restore a snapshot into a new or existing volume, run the following from the runtime directory. This replaces the volume's database.

```sh
docker compose stop ciabot
docker compose -f compose.yaml run --rm -T --no-deps --entrypoint sh ciabot -c \
  'cat > /tmp/backup.db && sqlite3 "$CIABOT_DB" ".restore /tmp/backup.db"' < ciabot-backup.db
docker compose up --no-build --wait
```

### Optional Tailscale exit node

By default the bot connects directly. On Linux with `/dev/net/tun`, the [Compose override](compose.tailscale.yaml) gives the bot a shared network namespace with a dedicated Tailscale container. Only that container receives the TUN device, network administration capability and auth key. SSH, image builds, Git pulls and unrelated containers use the host's routing. If the host already uses an exit node, `sudo tailscale set --exit-node=` clears that selection. [Tailscale Docker guide](https://tailscale.com/blog/docker-tailscale-guide) · [Exit node settings](https://tailscale.com/docs/features/exit-nodes/use)

1. Choose an approved exit node that the new tailnet device can use. Save a non-ephemeral Tailscale auth key as the only line in `tailscale.key` beside `.env`. Set its permissions to `600`. Both files are ignored by Git and excluded from the image build.
2. Uncomment `COMPOSE_FILE=compose.yaml:compose.tailscale.yaml` and `TS_EXIT_NODE=100.101.102.103` in `.env`. Substitute the exit node's Tailscale IP. Leave both settings in place for future updates.
3. Deploy from the workstation or apply the change to an existing deployment with `docker compose up --no-build --wait`. When upgrading, copy both `compose.tailscale.yaml` and `Tools/exit-node.sh` to their matching locations first.

The [sidecar health check](Tools/exit-node.sh) tests HTTPS through the exit node every 10 seconds after the previous check finishes. It tries Cloudflare first and Google if that fails. After three consecutive failed checks the bot uses the droplet's direct connection and public IP. This works at startup too. Discord may reconnect when the route changes.

During fallback, only the probe account keeps testing the tunnel. Two consecutive successes return the bot to the exit node. The sidecar keeps its Tailscale session and exit selection throughout. To check the active route, run `docker compose exec ciabot ip -4 route get 1.1.1.1`. Look for `dev tailscale0` for the exit node or `dev eth0` for direct access.

To change nodes, update `TS_EXIT_NODE` and run `docker compose up --no-build --wait`. To return permanently to direct networking, run `docker compose down` with the override active, comment out both settings and run `docker compose up --no-build --wait`.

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
