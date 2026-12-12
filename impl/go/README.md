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
- A Discord application with a bot user. In the [Developer Portal](https://discord.com/developers/applications),
  on the **Bot** tab, switch on the **Message Content Intent** (privileged) and copy the token.
  Use your own application and a test server for development; see [CONTRIBUTING.md](../../CONTRIBUTING.md).

## Configuration

All settings come from environment variables. Copy [.env.example](.env.example) to `.env` for local
runs (`.env` is gitignored).

| Variable | Required | Meaning |
|---|---|---|
| `DISCORD_TOKEN` | yes | Bot token. Never logged. |
| `CIABOT_DB` | no | SQLite database file. Default `$STATE_DIRECTORY/ciabot.db` when systemd sets `STATE_DIRECTORY`, else `./ciabot.db`. |
| `CIABOT_DEV_GUILD_ID` | no | Register slash commands in this one server (instant) instead of globally (can take a while to appear). For development. Without it, the bot removes any server-only commands left over from dev mode in each server it is in, so commands don't show twice. |
| `CIABOT_YTDLP` | no | Path to yt-dlp for video uploads, or `off` to switch uploads off. Default: `yt-dlp` next to the binary, then on `PATH`. |

Per-server settings (trigger words, chances, tallies, pause) live in the database and are changed with
slash commands, not env vars.

## Video uploads

For embed-fix rules with `upload` on (Instagram by default), the bot posts the post's video itself
and falls back to the fixer link when it can't ([spec section 8.8](../../spec/SPEC.md)). It needs
[yt-dlp](https://github.com/yt-dlp/yt-dlp) on the host: the standalone `yt-dlp_linux` release binary
next to `ciabot` works. Keep it current (`yt-dlp -U`), since sites change and old versions stop working.
Without yt-dlp the bot logs a warning at startup and only posts links.

- The video is held in memory, not kept anywhere, and dropped once it's posted (the smaller-version
  case below also writes a temp file, deleted right after). One video at a time is fetched and posted;
  at most 50 MiB, or less when the server's upload limit is lower (20 MiB, 50 MiB at boost level 2,
  100 MiB at level 3). If a video takes too long, its link goes out instead.
- The full file usually fits, and needs nothing but yt-dlp. When it doesn't, and `ffmpeg` and `ffprobe`
  are next to the binary or on `PATH`, the bot picks the best smaller version that fits and stream-copies
  it with its audio into one MP4 (no re-encoding). Without them, a video too big gets the link.
- `ciabot video [-limit MiB] <link>` fetches one video the way an upload would and reports what it got,
  without Discord. Use it to check a host: `ciabot video -limit 1 <link>` makes it pick a smaller version.
- Memory, with systemd's `MemoryMax` in mind: posting a video holds it about twice (disgo builds the
  request in memory), and the standalone `yt-dlp_linux` unpacks about 85 MB into `/tmp` while it runs,
  which a private tmpfs `/tmp` counts against the service. A stopped yt-dlp gets SIGTERM, so it cleans
  that up. The Go heap's soft limit is set to 3/4 of the cgroup's `MemoryMax`, unless `GOMEMLIMIT` is set.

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

## Inviting the bot

Gateway intents: Guilds, Guild Messages, Message Content. Permissions the bot needs: View Channels, Send Messages, Send Messages in Threads, Read Message History,
Manage Messages, Manage Webhooks, Add Reactions, Use External Emojis, Embed Links, Attach Files. Embed fixes need Embed Links
to reply with a preview, Attach Files to upload videos, and Manage Messages to hide the original's; a bot invited before them needs Embed Links
and Attach Files (and Send Messages in Threads, for threads) added to its role. Administrator works too but isn't needed, and is a bigger blast radius
if the token ever leaks.

## Commands

| Command | Who | What |
|---|---|---|
| `/cia status` | anyone | What the agency is up to in this server. |
| `/leaderboard tally:` | anyone | A tally's top 10, under its header. Visible to the channel. |
| `/cia-admin pause\|resume\|words\|styles\|set\|channels` | mods | Redaction settings. |
| `/cia-admin embeds add\|remove\|list`, `/cia-admin set embeds:` | mods | Embed fixes: the bot replies to Instagram, Twitter/X, TikTok, Reddit and Bluesky links with a fixer link that previews, and hides the original's preview. Instagram videos are uploaded as files instead; `embeds add upload:` turns that on or off per site. |
| `/tally create\|delete\|reset\|list\|words-add\|words-remove\|reaction\|header\|cooldown\|skip-urls` | mods | Reaction tallies. |
| `/cia-admin export [data:]`, `/cia-admin import file:` | mods | Settings and tallies as a TOML file to edit or load in another server, and with `data:true` a JSON file with the pause and tally counts, to move the server to another bot account (import the settings file first, then the data file). An import shows what it would change, with buttons to confirm or cancel. Keys this bot doesn't know, like settings other implementations have, are ignored and listed. |

Mods are members with Manage Messages; server admins can change who may use `/cia-admin` and
`/tally` in Server Settings > Integrations. Every server starts with the `js` tally. Exact
behavior is in [spec/SPEC.md](../../spec/SPEC.md) sections 2.3, 2.5, 5, 6 and 8.
