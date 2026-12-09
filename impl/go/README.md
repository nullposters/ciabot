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

- Go (the version in [go.mod](go.mod)) to build. Nothing is needed on the machine that runs it.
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

Per-server settings (trigger words, chances, tallies, pause) live in the database and are changed with
slash commands, not env vars.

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
Manage Messages, Manage Webhooks, Add Reactions, Use External Emojis, Embed Links. Embed fixes need Embed Links
to reply with a preview and Manage Messages to hide the original's; a bot invited before them needs Embed Links
(and Send Messages in Threads, for threads) added to its role. Administrator works too but isn't needed, and is a bigger blast radius
if the token ever leaks.

## Commands

| Command | Who | What |
|---|---|---|
| `/cia status` | anyone | What the agency is up to in this server. |
| `/leaderboard tally:` | anyone | A tally's top 10, under its header. Visible to the channel. |
| `/cia-admin pause\|resume\|words\|styles\|set\|channels` | mods | Redaction settings. |
| `/cia-admin embeds add\|remove\|list`, `/cia-admin set embeds:` | mods | Embed fixes: the bot replies to Instagram, Twitter/X, TikTok, Reddit and Bluesky links with a fixer link that previews, and hides the original's preview. |
| `/tally create\|delete\|reset\|list\|words-add\|words-remove\|reaction\|header\|cooldown\|skip-urls` | mods | Reaction tallies. |

Mods are members with Manage Messages; server admins can change who may use `/cia-admin` and
`/tally` in Server Settings > Integrations. Every server starts with the `js` tally. Exact
behavior is in [spec/SPEC.md](../../spec/SPEC.md) sections 5, 6 and 8.
