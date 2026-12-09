# CIABot: Go implementation

The mainline implementation, and the only one that runs as the production bot. One small static
binary, SQLite for storage, one process serving any number of servers with per-server settings.
It implements the behavior contract in [spec/SPEC.md](../../spec/SPEC.md) and is tested against the
shared cases in [spec/cases/](../../spec/cases/).

> **Status:** the store, the matcher and redaction engine, the cover-up pipeline (webhook replay +
> delete), CI and the commands (`/cia status` for anyone, `/cia-admin` for mods) are built. The
> tallies are next. The design is in [docs/REWRITE-PLAN.md](../../docs/REWRITE-PLAN.md).

All commands below run from this folder (`impl/go`).

## Requirements

- Go (the version in [go.mod](go.mod)) to build. Nothing is needed on the machine that runs it.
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
     Discord closes the connection (close code 4014) and the bot exits with an error. The bot doesn't
     need the Presence or Server Members intents.
   - Optional: switch off **Public Bot** so only you can add it to servers.
3. **General Information** tab: copy the **Application ID** for the invite URL below.

### Invite URL

Replace `YOUR_APPLICATION_ID` and open the link while signed in as someone who can manage the server:

```
https://discord.com/oauth2/authorize?client_id=YOUR_APPLICATION_ID&scope=bot+applications.commands&permissions=537209920
```

The scopes are `bot` (join the server) and `applications.commands` (slash commands). `537209920`
is exactly the permissions in [spec/SPEC.md](../../spec/SPEC.md#7-discord-permissions-and-intents) and
[docs/REWRITE-PLAN.md](../../docs/REWRITE-PLAN.md#permissions), and nothing else:

| Permission | Value | Why |
|---|---|---|
| View Channels | `1024` | See messages. |
| Send Messages | `2048` | Command replies. |
| Manage Messages | `8192` | Delete the original of a message it covers up (other users' messages). |
| Read Message History | `65536` | Act on messages and quote the message they reply to. |
| Add Reactions | `64` | Tally reactions. |
| Use External Emojis | `262144` | Tally reactions with a custom emoji. |
| Manage Webhooks | `536870912` | Create the per-channel webhook that replays a message under the author's name and avatar. |

You can also pick these on the **OAuth2 → URL Generator** tab of the portal. Gateway intents aren't
part of the URL; they're the toggle in step 2.

**Administrator** works too but isn't required: Manage Messages is what lets the bot delete other
people's messages. Granting Administrator means a leaked token hands over the whole server. If you
take permissions away in a channel, the bot logs which one is missing and leaves messages alone there.

Mod commands such as `/cia-admin` default to members with **Manage Messages**. Server admins can
change who sees them under **Server Settings → Integrations**.

## Run under systemd

[deploy/ciabot.service.example](deploy/ciabot.service.example) is a generic, hardened unit: a
throwaway user (`DynamicUser`), a read-only system except its own state directory, no capabilities,
no new privileges, a system call filter, and outbound network only. The bot listens on no port, so
there's nothing to open in a firewall. The paths below are examples; change them to suit your machine
(and in the unit too).

### 1. Get the binary

Build it on any machine (see [Build](#build)), which gives you `bin/ciabot` for `linux/amd64`. Or
download `ciabot-linux-amd64` and its `.sha256` from a [release](https://github.com/nullposters/ciabot/releases),
check them, and put the binary where step 2 expects it:

```sh
gh attestation verify ciabot-linux-amd64 --repo nullposters/ciabot
sha256sum -c ciabot-linux-amd64.sha256
mkdir -p bin && cp ciabot-linux-amd64 bin/ciabot
```

Releases are published as unsigned pre-releases; one is approved for deployment once the maintainer
attaches its `.minisig` signature. Building it yourself is always an option.

### 2. Install it

On the machine that runs the bot:

```sh
sudo install -m 0755 bin/ciabot /usr/local/bin/ciabot
```

### 3. Fill in the env file

```sh
sudo install -d -m 0700 /etc/ciabot
sudo install -m 0600 .env.example /etc/ciabot/ciabot.env
sudoedit /etc/ciabot/ciabot.env
```

Set `DISCORD_TOKEN`. The other settings are in [Configuration](#configuration). Leave `CIABOT_DB`
unset: systemd sets `STATE_DIRECTORY`, so the database goes to `/var/lib/ciabot/ciabot.db`, which is the
only place the unit lets the bot write. systemd reads this file as root before it drops privileges,
so it stays `root:root` with mode `0600`. Use plain `KEY=value` lines, as in `.env.example`.

### 4. Install and start the unit

```sh
sudo install -m 0644 deploy/ciabot.service.example /etc/systemd/system/ciabot.service
sudo systemctl daemon-reload
sudo systemctl enable --now ciabot
```

### 5. Check the logs

The bot logs to stdout, which systemd sends to the journal:

```sh
systemctl status ciabot
journalctl -u ciabot -f              # follow
journalctl -u ciabot -b --no-pager   # since boot
```

A good start logs `starting ciabot` and then `connected to gateway`. `invalid configuration` means the
env file is wrong; the unit doesn't restart on that (exit code 2), so fix the file and
`sudo systemctl restart ciabot`.

Any other exit restarts after 30 seconds, up to 5 times in 10 minutes. A wrong token or a switched-off
Message Content intent also exits (code 1) and won't fix itself, so the cap keeps it from logging in to
Discord over and over. Once it gives up, `systemctl status` shows it failed. Fix the cause, then:

```sh
sudo systemctl reset-failed ciabot
sudo systemctl restart ciabot
```

### Upgrading

Install the new binary over the old one (as in steps 1 and 2) and restart:

```sh
sudo install -m 0755 bin/ciabot /usr/local/bin/ciabot
sudo systemctl restart ciabot
```

### Notes

- **Data:** with `DynamicUser`, systemd keeps the state directory at `/var/lib/private/ciabot` and
  links `/var/lib/ciabot` to it. The database holds webhook tokens, so keep backups root-only. To
  back up, stop the service and copy `ciabot.db` with `sudo install -m 0600 -o root -g root`, or,
  if the `sqlite3` command-line tool is installed (the bot itself doesn't need it), run
  `sudo sh -c 'umask 077; sqlite3 /var/lib/ciabot/ciabot.db ".backup /root/ciabot-backup.db"'`
  while it runs.
- **More than one bot:** each instance needs its own application and token. Copy the unit under a
  new name (e.g. `ciabot-test.service`) and give it its own `EnvironmentFile` and `StateDirectory`.
- **Hardening score:** `systemd-analyze security ciabot` shows what the unit locks down. If you
  loosen something for your setup, keep `ProtectSystem=strict` and leave the token file root-only.

## Commands

| Command | Who | What |
|---|---|---|
| `/cia status` | anyone | What the agency is up to in this server. |
| `/cia-admin ...` | mods (Manage Messages) | Pause and resume, trigger words, styles, chances and channels. |
