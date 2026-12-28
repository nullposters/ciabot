# CIABot: Go implementation

The mainline implementation, and the only one that runs as the production bot. One small static
binary, SQLite for storage, one process serving any number of servers with per-server settings.
It implements the behavior contract in [spec/SPEC.md](../../spec/SPEC.md) and is tested against the
shared cases in [spec/cases/](../../spec/cases/).

> **Status:** the store, the matcher and redaction engine, the cover-up pipeline (webhook replay +
> delete), tallies with leaderboards, CI and the commands are built. The design is in
> [docs/REWRITE-PLAN.md](../../docs/REWRITE-PLAN.md).

All commands below run from this folder (`impl/go`).

## Requirements

- Go (the version in [go.mod](go.mod)) to build. Nothing else is needed on the machine that runs it,
  except for video uploads (below).
- A Discord application with a bot user and the **Message Content Intent** switched on; see
  [Discord Developer Portal setup](#discord-developer-portal-setup). Use your own application and a
  test server for development; see [CONTRIBUTING.md](../../CONTRIBUTING.md).
- To run it as a service: Linux with systemd; see [Run under systemd](#run-under-systemd).

## Configuration

All settings come from environment variables. Copy [.env.example](.env.example) to `.env` for local
runs (`.env` is gitignored).

| Variable | Required | Meaning |
|---|---|---|
| `DISCORD_TOKEN` | yes | Bot token. Never logged. |
| `CIABOT_DB` | no | SQLite database file. Default `$STATE_DIRECTORY/ciabot.db` when systemd sets `STATE_DIRECTORY`, else `./ciabot.db`. |
| `CIABOT_DOSSIERS` | no | `enlist` for the spec's [dossiers](#dossiers), which people opt into, `roster` for Go's own, `off` (the default) for none. It covers every server the bot is in. |
| `CIABOT_DOSSIER_SOCKET` | no | Absolute Unix socket path for the local dossier topic worker. Without it, activity still counts. |
| `CIABOT_TOPIC_SOCKET` | no | Absolute path of a local topic worker's Unix socket, for tally topics, key word redaction and the interests of `enlist` dossiers. Must differ from `CIABOT_DOSSIER_SOCKET`. |
| `CIABOT_DOSSIER_THRESHOLD` | no | Minimum topic cosine score, from 0 to 1. Defaults to 0.35. |
| `CIABOT_DEV_GUILD_ID` | no | Register slash commands in this one server (instant) instead of globally (can take a while to appear). For development. Without it, the bot removes any server-only commands left over from dev mode in each server it is in, so commands don't show twice. |
| `CIABOT_YTDLP` | no | Path to yt-dlp for video uploads, or `off` to switch uploads off. Default: `yt-dlp` next to the binary, then on `PATH`. |
| `CIABOT_ANNOUNCE_CHANNEL_ID` | no | A channel ID. When the bot starts on a build it hasn't announced, it posts there once with the release and commit, the previous build, signature status, and startup time. Release binaries include the commits added since the last announced build when that build is in their history. Long lists link to the full comparison. Restarts on the same build post nothing. The last announced version is kept in `announced-version` next to the database. The bot needs View Channel and Send Messages there. |
| `CIABOT_SYNC_CHANNEL` | no | The ID of a private text channel in a server this bot shares with other CIABots. Set it together with `CIABOT_SYNC_PEERS`, or neither. See [Sync](#sync). |
| `CIABOT_SYNC_PEERS` | no | The user IDs of the other bots to sync with, comma-separated, at most 25. |
| `CIABOT_SYNC_ACT` | no | `true` (the default) or `false`. With `false` the bot keeps syncing but acts on no message in the synced server, and shows as Idle. |
| `CIABOT_COMMAND_NAME` | no | The name of the bot's commands: `/<name>` and `/<name>-admin`, in every server. Default: `cia`. 1 to 26 of `a-z`, `0-9`, `-` and `_`, and not `tally` or `leaderboard`. |
| `CIABOT_RAADS_URL` | no | An `https://` page where people can take the RAADS-R, which `/cia raads take` links to. At most 500 characters. A bad link stops the bot at startup. |

Per-server settings (trigger words, chances, tallies, pause) live in the database and are changed with
slash commands, not env vars.

## Video uploads

Only with `/cia-admin set embeds_mode:reply`: replacing messages, the default for new servers, uploads
nothing. For embed-fix rules with `upload` on (Instagram by default), the bot posts the post's video itself
and falls back to the fixer link when it can't ([spec section 8.8](../../spec/SPEC.md)). It needs
[yt-dlp](https://github.com/yt-dlp/yt-dlp) on the host: the standalone `yt-dlp_linux` release binary
works, installed as `/usr/local/bin/yt-dlp` or wherever `CIABOT_YTDLP` points. With
[pull deploy](deploy/PULL-DEPLOY.md), don't put it next to `ciabot`: each release gets a new folder and
the old ones are deleted. The same goes for `ffmpeg` and `ffprobe`. Keep yt-dlp current (`yt-dlp -U`), since sites change and old versions stop working.
Without yt-dlp the bot logs a warning at startup and only posts links.

- Uploads work for links to a video on Instagram, TikTok, Facebook, Reddit and Twitter/X. A rule with
  `upload` on for any other site, Bluesky included, posts its link, and so does a link to anything else
  (a profile, a photo post, a live stream). On Twitter/X that goes for GIFs too. Of a post
  with several attachments, the first video is posted, counting from the one the link names (`/photo/2`).
- The video is held in memory, not kept anywhere, and dropped once it's posted (the smaller-version
  case below also writes temp files, deleted right after). At most two videos are fetched and posted
  at once, from different servers; at most 50 MiB each, or less when the server's upload limit is lower (20 MiB, 50 MiB at boost level 2,
  100 MiB at level 3). If a video takes too long, its link goes out instead.
- What gets posted is H.264, so it plays in every Discord client, phones included: the best single
  file with the video's own sound that fits. The file's own header has to say so, whatever yt-dlp
  calls it, and a file that isn't an MP4 video by its header gets the link. When none
  fits, and `ffmpeg` and `ffprobe` are next to the binary or on `PATH`, the bot stream-copies a smaller
  H.264 rendition with its audio into one MP4, and failing that re-encodes the video to H.264/AAC sized
  to the limit (480p, or 360p when that leaves too little bitrate). Without them, such a video gets the
  link. A VP9, AV1 or HEVC rendition is never stream-copied: recent Instagram reels list only VP9 below
  the full file, so a reel too big to post whole is re-encoded.
- One re-encode runs at a time in the whole bot, and no other video's yt-dlp or ffmpeg starts while it
  does. It has one decoder and one encoder thread, works on the video as the bot downloads it, and gets
  3 minutes. It isn't tried for a video over 4 and a half minutes, a source known to be over 150 MiB
  (50 MiB when its header comes last) or more than 1920 pixels on a side, or one that would need under
  300 kbit/s of video to fit: those get the link. Other videos wait for it as for any upload, and get
  their link after 90 seconds.
- `ciabot video [-limit MiB] <link>` fetches one video the way an upload would and reports what it got,
  without Discord. Use it to check a host: `ciabot video -limit 1 <link>` makes it pick a smaller version,
  or re-encode when the site has none in H.264. It also says which format it used and whether it
  re-encoded, and how long that took tells you whether the host is fast enough.
- Memory, with systemd's `MemoryMax` in mind: two videos can be fetched or posted at once, but a re-encode
  shares with at most one other video's post. Posting a video holds it about twice (disgo builds the
  request in memory), and the standalone `yt-dlp_linux` unpacks about 85 MB per fetch into `/tmp` while it runs,
  which a private tmpfs `/tmp` counts against the service. A stopped yt-dlp gets SIGTERM, so it cleans
  that up. A re-encode adds its ffmpeg, about 120 MB for a source up to 1080p (measured on Linux with
  ffmpeg 8), and its output, at most the upload limit, sits in `/tmp` until the bot has read it. An audio
  track, and a source whose header comes last, sit there while ffmpeg reads them, at most 50 MiB each. The Go
  heap's soft limit is set to 3/4 of the cgroup's `MemoryMax`, unless `GOMEMLIMIT` is set.
- On Linux, with a memory limit on the service (cgroup v2, like systemd's `MemoryMax`), the bot checks
  the service's memory 10 times a second while yt-dlp or ffmpeg runs. It counts what the kernel can't
  take back by itself: files in a tmpfs `/tmp` count, file cache nobody uses doesn't. At 85% of the
  limit it stops every video tool that's running, with the processes they started, their temp files
  are removed, and the bot keeps running. The link goes out with a note before it: "Stopped processing
  the video because the bot was running low on memory. Here's the link instead." The log has a warning
  with the memory used and the limit (`used_bytes`, `limit_bytes`): if it shows up often, raise
  `MemoryMax`. At startup the log says whether the check is on; without a limit, without cgroup v2 or
  on another system it's off, and uploads work as before.
- On Linux each process of yt-dlp may allocate 160 MiB, and of ffmpeg 256 MiB (they need up to about 65
  and 175); one that wants more fails, and the link goes out, with the same note and a warning with the
  tool's limit (`tool_limit_bytes`). A spike can beat the check, so these limits stay. On Windows the
  limit is the same. When one ends, the processes it started are stopped too (on Linux those in its
  process group, where yt-dlp
  and ffmpeg leave theirs).
- The bot downloads videos itself, over https from public addresses only, and hands ffmpeg the bytes.
  No proxy is used, by the bot for videos or by yt-dlp, whatever `HTTPS_PROXY` says. With Linux 6.7 or
  later, yt-dlp can only connect to port 443 (and 53) over TCP, and ffmpeg to nothing.

### TikTok and Facebook

Uploads work for TikTok and Facebook links too, once a mod turns them on:

```
/cia-admin embeds add site:tiktok.com host:tnktok.com upload:True
/cia-admin embeds add site:facebook.com host:facebed.com upload:True
/cia-admin embeds add site:fb.watch host:facebed.com upload:True
```

- TikTok: video links and short links (`vm.`, `vt.`, `/t/`), which cost one extra request to find their
  video. Profiles, live streams and photo posts get the link. TikTok needs a yt-dlp build with `curl_cffi`.
- Facebook: `/reel/<id>`, `/<page>/videos/<id>/`, posts by their id and share links (`/share/r/`, `/share/v/`,
  `/share/<code>/`). A share link costs one extra request to find its video.
- `facebook.com/watch/?v=<id>` keeps the video id in the query, which a rule drops unless `keep_query`
  is on. With it dropped, the link can't be fetched and its fixed link is dead; with it on, the rest of
  the query is kept too.
- `fb.watch` needs its own rule, and no fixer serves its paths, so its fallback link doesn't preview.

## Build

Pure Go, no cgo, so it cross-compiles from Windows, macOS or Linux to a static `linux/amd64` binary at `bin/ciabot`:

```powershell
./build.ps1          # add -Test to run go vet and go test first
```

```sh
make build
```

## Tests

```sh
go vet ./...
go test ./...
```

## Run locally

```powershell
Get-Content .env | ForEach-Object { if ($_ -match '^\s*([^#=]+)=(.*)$') { Set-Item "env:$($matches[1].Trim())" $matches[2] } }
go run ./cmd/ciabot
```

```sh
set -a; . ./.env; set +a
go run ./cmd/ciabot
```

Logs go to stdout. `Ctrl+C` (SIGINT) or SIGTERM shuts it down cleanly.

## Discord Developer Portal setup

One application per running bot. For development, make your own and use your own test server.

1. In the [Developer Portal](https://discord.com/developers/applications), click **New Application**
   and name it.
2. **Bot** tab: this is the bot user (Discord creates it with the application).
   - Click **Reset Token** and copy the token into `DISCORD_TOKEN`. Discord shows it only once. Treat
     it like a password: never commit it or paste it anywhere. If it leaks, reset it here right away.
   - Under **Privileged Gateway Intents**, switch on **Message Content Intent** and save. Without it
     Discord closes the connection and the bot exits with an error. Switch on **Presence Intent** only
     for [sync](#sync), and **Server Members Intent** only for [`roster` dossiers](#roster).
   - Optional: switch off **Public Bot** so only you can add it to servers.
3. **General Information** tab: copy the **Application ID** for the invite URL below.

### Invite URL

Replace `YOUR_APPLICATION_ID` and open the link while signed in as someone who can manage the server:

```
https://discord.com/oauth2/authorize?client_id=YOUR_APPLICATION_ID&scope=bot+applications.commands&permissions=275415166016
```

The scopes are `bot` (join the server) and `applications.commands` (slash commands). The number is
exactly the permissions in [spec section 7](../../spec/SPEC.md#7-discord-permissions-and-intents):

| Permission | Why |
|---|---|
| View Channels | See messages. |
| Send Messages, Send Messages in Threads | Command replies and embed-fix replies. |
| Read Message History | Act on messages and quote the message they reply to. |
| Manage Messages | Delete the original of a message it replaces, and hide the original's preview. |
| Manage Webhooks | Create the per-channel webhook that reposts a message under the author's name and avatar. |
| Add Reactions, Use External Emojis | Reactions, also with custom emoji. |
| Embed Links | Embed-fix replies show a preview. |
| Attach Files | Upload videos, and `sync.json` with sync. |

You can also pick these on the **OAuth2 > URL Generator** tab of the portal. A bot invited with fewer
needs the missing ones added to its role. **Administrator** works too but isn't needed: with it, a
leaked token hands over the whole server.

## Run under systemd

[deploy/ciabot.service.example](deploy/ciabot.service.example) is a generic, hardened unit: a
throwaway user (`DynamicUser`), a read-only system except its own state directory and a private `/tmp`,
no capabilities, a system call filter, memory and task limits, and local and private network addresses
blocked. The bot listens on no port, so there's nothing to open in a firewall. The paths below
are examples; if you change them, change them in the unit too.

1. **Get the binary.** [Build](#build) it on any machine, which gives you `bin/ciabot`. Or download
   `ciabot-linux-amd64` and its `.sha256` from a
   [release](https://github.com/nullposters/ciabot/releases) and check them:

   ```sh
   gh attestation verify ciabot-linux-amd64 --repo nullposters/ciabot \
     --signer-workflow nullposters/ciabot/.github/workflows/release.yml --source-ref refs/heads/main
   sha256sum -c ciabot-linux-amd64.sha256
   mkdir -p bin && cp ciabot-linux-amd64 bin/ciabot
   ```

   To have the host install new releases by itself, follow
   [deploy/PULL-DEPLOY.md](deploy/PULL-DEPLOY.md) instead of steps 1 and 2, and leave `--now` out of
   step 4: that guide starts the bot once there is a release to run.
2. **Install it:** `sudo install -m 0755 bin/ciabot /usr/local/bin/ciabot`
3. **Fill in the env file:**

   ```sh
   sudo install -d -m 0700 /etc/ciabot
   sudo install -m 0600 .env.example /etc/ciabot/ciabot.env
   sudoedit /etc/ciabot/ciabot.env
   ```

   Set `DISCORD_TOKEN`; the other settings are in [Configuration](#configuration). Leave `CIABOT_DB`
   unset, so the database goes to `/var/lib/ciabot/ciabot.db`, where the unit lets the bot write.
   systemd reads the file as root before it drops privileges, so it stays `root:root` with mode `0600`.
4. **Install and start the unit:**

   ```sh
   sudo install -m 0644 deploy/ciabot.service.example /etc/systemd/system/ciabot.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now ciabot
   ```
5. **Check the logs:** `journalctl -u ciabot -f`. A good start logs `starting ciabot` and then
   `connected to gateway`.

Things to know:

- **When it exits.** After an error or a crash, or when Discord can't be reached at startup, it is
  started again 5 minutes later, for as long as it takes. So a mistake in the settings doesn't show as
  `failed`: check the logs. After fixing one, `sudo systemctl restart ciabot` skips the wait. Don't
  shorten it: Discord resets the token of a bot that logs in more than 1,000 times a day, and with
  sync one start can log in twice.
- **Memory.** `MemoryMax` covers the bot and the video tools it runs. When they reach it, the kernel
  kills the biggest process, normally the tool, and `OOMPolicy=continue` keeps the bot running; that
  video goes out as a link. In a unit of your own, set `OOMPolicy=continue` too: systemd's default
  stops the bot.
- **DNS.** The unit blocks loopback and private addresses except `127.0.0.53`, the systemd-resolved
  stub. If the host resolves names some other way, allow that address with `systemctl edit ciabot`
  and an `IPAddressAllow=` line under `[Service]`.
- **What the network block leaves open.** Services on the same machine that listen on all addresses can
  still be reached through `127.0.0.53`, and so can public addresses of the machine and its network.
  Add those, and for IPv6 the network's prefix, to `IPAddressDeny=` the same way.
- **Topic worker.** For the bot to open its socket, set `SupplementaryGroups=` to the socket's group.
- **Upgrading.** Install the new binary over the old one and `sudo systemctl restart ciabot`.
- **Backups.** The database holds webhook tokens, so keep copies root-only. Stop the service and copy
  `ciabot.db`, or, while it runs,
  `sudo sh -c 'umask 077; sqlite3 /var/lib/ciabot/ciabot.db ".backup /root/ciabot-backup.db"'`.
- **More than one bot.** Each needs its own application and token. Copy the unit under a new name and
  give it its own `EnvironmentFile` and `StateDirectory`. With pull deploy, see
  [More than one bot](deploy/PULL-DEPLOY.md#more-than-one-bot) there.

## Commands

| Command | Who | What |
|---|---|---|
| `/cia status` | anyone | What the agency is up to in this server. |
| `/cia leaderboard tally:` | anyone | A tally's top 10, under its header. Visible to the channel. |
| `/cia raads set\|view\|forget\|take\|leaderboard` | anyone | Save, see or delete your own RAADS-R total (0 to 240) in this server, get a link to take it, or see the server's top 10. Only you see the replies, but every saved score counts for the leaderboard, which anyone in the server can open. |
| `/cia-admin pause\|resume\|words\|styles\|set\|channels` | mods | Redaction settings, and switches for tallies and reactions to people. |
| `/cia-admin reactions add\|remove\|list` | mods | React to a person's messages some of the time. |
| `/cia-admin exclude add\|remove\|list` | mods | Leave users or roles out of features. |
| `/cia-admin embeds add\|remove\|list`, `/cia-admin set embeds: embeds_mode:` | mods | Embed fixes for Instagram, Twitter/X, TikTok, Reddit and Bluesky links, with a fixer link that previews and a fake tracking query. With `embeds_mode:replace` (new servers) the bot reposts the message with its links fixed. With `reply` (servers set up before the setting existed), or when it can't repost, it replies with the links and hides the original's preview. With `reply`, Instagram videos are uploaded as files instead (TikTok and Facebook can be too, see Video uploads); `embeds add upload:` turns that on or off per site. |
| `/cia-admin embeds sticker [sticker:] [chance:] [cooldown:]` | mods | Reply with one of the server's stickers when a link had tracking junk. No options turns it off. Cooldowns are kept in memory, so a restart ends them. |
| `/cia-admin tally create\|delete\|reset\|list\|words-add\|words-remove\|reaction\|header\|cooldown\|skip-urls` | mods | Reaction tallies. |
| `/cia-admin tally topic\|test` | mods | Count messages by what they're about, see [Topics](#topics). |
| `/cia-admin export [data:]`, `/cia-admin import file:` | mods | Settings and tallies as a TOML file to edit or load in another server, and with `data:true` a JSON file with the pause, tally counts and RAADS-R scores, to move the server to another bot account (import the settings file first, then the data file). An import shows what it would change, deletions first, with buttons to confirm or cancel. A list too long for a message comes as a file. An import takes at most 256 KB of settings, and an export over that says so. Keys this bot doesn't know, like settings other implementations have, are ignored and listed. |
| `/cia-admin sync push` | mods | Make every synced bot exactly like this one, see [Sync](#sync). |

Mods are members with Manage Messages; server admins can change who may use `/cia-admin` in
Server Settings > Integrations. Permissions set there for the old `/tally` don't carry over to it.
Every server starts with the `js` tally. Exact
behavior is in [spec/SPEC.md](../../spec/SPEC.md) sections 2.3, 2.5, 5, 6, 8, 11 and 12.

## Message rules

- `/cia-admin words add-bulk` adds comma-separated trigger words in one save. A server can have
  1,000 of them.
- A message starting with the bypass prefix is left alone entirely: no redaction, tally, embed fix,
  reaction or dossier entry. `/cia-admin channels scope covers:everything` does the same outside the
  channel list.
- New servers redact 0.5% of messages without a trigger word. Servers set up before that existed
  keep it off until a mod sets `/cia-admin set random_chance:`.
- `/cia-admin exclude` leaves a user or role out of `redaction`, `tallies`, `embeds`, `reactions`,
  `dossiers` or everything. With `dossiers`, new messages aren't recorded; an existing file stays
  until `/cia-admin dossier remove-user` (`roster`) or `/cia dossier forget` (`enlist`). In
  `roster`, they also can't be added, and their file can't be viewed.

## Topics

Off by default. With a [local topic worker](dossier-worker/README.md) running, set
`CIABOT_TOPIC_SOCKET` to its socket. Messages never leave the machine. Then:

- `/cia-admin tally create topic:` or `/cia-admin tally topic` makes a tally count messages close to
  its examples, and `/cia-admin tally test` shows how a message scores.
- `/cia-admin set random_mode:keywords` makes random redaction pick a message's key words.
- `enlist` [dossiers](#dossiers) score enlisted people's messages for interests.

Run a separate worker from the `roster` dossiers' one, so neither waits for the other. `/cia status` shows
the model's state. While it isn't ready, tallies count by words and random redaction picks random
words.

## Sync

Several CIABots, each run by its own operator, can share one server ([spec section
13](../../spec/SPEC.md)). They post their changes as `sync.json` files in a private channel and
apply each other's, and for each message one of them acts while the rest leave it alone.

Setup, for each bot:

1. Make a text channel that `@everyone` can't see, where every bot has View Channel, Send
   Messages, Attach Files and Read Message History.
2. Set `CIABOT_SYNC_CHANNEL` to its ID and `CIABOT_SYNC_PEERS` to the user IDs of all the other
   bots. Every bot must list every other one, or they won't agree on who acts.
3. Switch on the **Presence Intent** (privileged) on the **Bot** tab of the Developer Portal. The
   bots use it to see which of them are online. If it is off, the bot logs an error, keeps
   syncing, and counts every other bot as offline: it acts on every message.

Only the server that owns the sync channel is synced. In every other server the bot works as it
does without sync. If the channel fails a check at startup (it isn't a text channel, `@everyone`
can see it, or the bot is missing a permission), the bot logs an error and doesn't sync until it
is restarted. If the check fails for a reason that can pass, such as an outage at Discord, the bot
tries again by itself, and then sends what it counted meanwhile.

A sync message that can't be downloaded is tried again for half an hour, while later ones wait, and
then left out with an error in the log. If that happens, run `sync push` from a bot that has
everything.

Everything in the spec syncs: settings and tallies, the pause, tally counts, dossiers and RAADS-R
scores. Things to know:

- Dossiers sync only with `CIABOT_DOSSIERS=enlist`. Without it, this bot keeps no opt-in dossiers, so
  it skips the other bots' and refuses `/cia-admin sync push`: a push without dossiers would delete
  theirs. `roster` dossiers never sync. The dossier settings do, in every mode.
- Without a topic worker, a tally's topic is kept and sent on, but this bot counts by words only.
- A server this bot already had keeps `random_chance` 0 and `embeds_mode` `reply`, and has no reaction rules or exclusions
  until they are set, and its settings events carry those values. When joining bots that already use
  these settings, run `sync push` from one of them before changing any setting here.
- `roster` dossier recording (below) is gated like everything else: this bot records a message only
  when it is the one acting on it.

### Role handshake proof of concept

In the private sync channel, set `CIABOT_SYNC_ROLE_GUILD` to its server ID and
`CIABOT_SYNC_ROLES=video` to announce video intent. `dossiers` claims dossier collection and
aggregation, and `none` observes with an empty claim. Bots refresh the claim every five minutes and
log the resolved owners. Use `CIABOT_SYNC_ROLE_PEERS` to include role-only peers without adding
those bots to the existing message election. It defaults to `CIABOT_SYNC_PEERS`. The handshake is opt-in and does not change message handling. See
[the wire contract](../../spec/SPEC.md#137-role-handshake-startup-proof-of-concept).

## Dossiers

Dossiers are off by default, and their commands aren't registered. There are two kinds, and a bot
has at most one. They share no commands or data: switching keeps the other kind's data, though
days older than 90 are always deleted.

### Enlist

`CIABOT_DOSSIERS=enlist` is the dossiers of [spec section 10](../../spec/SPEC.md), which Python has
too. It needs no extra intent.

- A mod turns them on with `/cia-admin set dossiers:true`. Then people decide for themselves with
  `/cia dossier enlist`, and `/cia dossier forget` deletes a file, even while dossiers are off.
- `/cia dossier view` shows a file to the person asking, or to the channel with `share:true`.
- `/cia-admin dossiers` edits the server's own interests, their examples and reactions, and the
  channels to record in.
- Messages are scored for interests with the worker at `CIABOT_TOPIC_SOCKET`, not
  `CIABOT_DOSSIER_SOCKET`. A message sent while it isn't ready, or that it takes too long over,
  counts without an interest.
- `/cia-admin export data:true` includes the dossiers, and importing them needs `enlist` mode too. The
  dossier settings are in settings files in every mode.

### Roster

Set `CIABOT_DOSSIERS=roster` and enable **Server Members Intent** for the application in the Discord
Developer Portal. Nothing is recorded in a server until someone with Manage Server activates them
there. For servers that need different dossiers, run a second bot. Initial activation uses
Discord's REST roster endpoint. The gateway continues using its normal intents.

- `/cia-admin dossier activate share_channel:#channel` announces collection and enrolls the
  eligible human members who are already in the server, except those excluded from dossiers. The
  sharing channel collects activity, and up to four more text or announcement channels can be
  selected.
- Use `/cia-admin dossier add-user user:@member` for members who join later. Use
  `remove-user` to stop collection and delete that member's file. Reactivation preserves the roster.
- `/cia-admin dossier set-topic` takes a topic name and two to eight example phrases separated
  by `|`. Start the [local MiniLM worker](dossier-worker/README.md) to classify topics. Cases
  still show activity when no topic worker is configured or available.
- `/cia-admin dossier topic-emoji name:Cheese emoji:🧀` sets a reaction for an existing topic.
  Use `emoji:off` to clear it. Examples and counts stay intact. The bot reacts on each new
  winning hit, including the first one. The two-hit minimum only affects the dossier view.
- `/cia dossier view` opens your file privately by default. Use `user:` to select another
  person and `share:true` to post activity from the designated sharing channel there.
- `/cia-admin dossier deactivate` stops collection and viewing. Daily totals expire after 90
  UTC calendar days. The bot stores aggregate activity and IDs for message deduplication.

`CIABOT_DOSSIERS` replaced the server list in `CIABOT_DOSSIER_GUILDS`. The old one does nothing now:
the bot logs a warning, and dossiers stay off unless `CIABOT_DOSSIERS` is set. Turning
them off keeps rosters and topics, but daily totals still expire after 90 days. A server taken off
the old list while its dossiers were active starts recording again in `roster`: use
`/cia-admin dossier deactivate` there.

Roster dossiers are Go's own, not in the spec: a mod activates them and picks who is on file. Their
data and activation are outside the generic settings and data transfer files.

Before the first rollout, back up the CIABot SQLite database. The dossier migration adds
schema version 2. Rolling back to a binary that predates that migration requires a database
compatible with that binary, such as the pre-upgrade backup.
