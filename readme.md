# CIABot

The glowiest bot in all of Discord. It watches for trigger words, and every so often "the government"
deletes your message and replays a censored copy under your own name and avatar. It also keeps
per-word reaction tallies with leaderboards. ~~It also props up based puppet dictators in South American countries.~~

This is the Go rewrite: one small static binary, SQLite for storage, one process serving any number of
servers with per-server settings. The old .NET bot is preserved at the `dotnet-final` tag.

> **Status:** scaffold. The bot connects and answers `/cia status`; redaction, tallies and the admin
> commands land in the next milestones. The design is in [docs/REWRITE-PLAN.md](docs/REWRITE-PLAN.md).

## Requirements

- Go (the version in [go.mod](go.mod)) to build. Nothing is needed on the machine that runs it.
- A Discord application with a bot user. In the [Developer Portal](https://discord.com/developers/applications),
  on the **Bot** tab, switch on the **Message Content Intent** (privileged) and copy the token.

## Configuration

All settings come from environment variables. Copy [.env.example](.env.example) to `.env` for local
runs (`.env` is gitignored).

| Variable | Required | Meaning |
|---|---|---|
| `DISCORD_TOKEN` | yes | Bot token. Never logged. |
| `CIABOT_DB` | no | SQLite database file. Default `$STATE_DIRECTORY/ciabot.db` when systemd sets `STATE_DIRECTORY`, else `./ciabot.db`. |
| `CIABOT_DEV_GUILD_ID` | no | Register slash commands in this one server (instant) instead of globally (can take a while to appear). For development. |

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

Tests: `go test ./...`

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

Gateway intents: Guilds, Guild Messages, Message Content. Permissions the bot will need once redaction
and tallies are in: View Channels, Send Messages, Read Message History, Manage Messages, Manage Webhooks,
Add Reactions, Use External Emojis. Administrator works too but isn't needed, and is a bigger blast radius
if the token ever leaks.

## Commands

| Command | Who | What |
|---|---|---|
| `/cia status` | anyone | What the agency is up to in this server. (Stub for now.) |

## ɴᴜʟʟposting

If you've somehow managed to stumble across this bot outside our little developer community, join us on
[Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting), or on our
[Discord server](https://discord.gg/nullclub).

## License

Open source under the [MIT license](LICENSE).
