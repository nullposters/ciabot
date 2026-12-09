# CIABot

A Python [discord.py](https://discordpy.readthedocs.io/) bot, and the glowiest bot in all of Discord. Every so often "the government" deletes your message and replays a censored copy under your own name and avatar. It also keeps per-word reaction tallies with leaderboards, ~~and props up based puppet dictators in South American countries~~.

One running bot serves any number of servers, each with its own settings.

## What it does

### The cover-up

- **Trigger words.** Moderators choose them per server (`/cia words add`). The bot rolls for each trigger word in a message, in order, and each later one is more likely to be redacted: 20% for the first, +15 points for each next one, up to 90%. With three trigger words, that's 20%, 35% and 50%. Not redacting anything is a normal outcome.
- **Random messages.** A message with no trigger words is picked 0.5% of the time. In a picked message, each word is redacted with 8%, and at least one always is. Set the chance to 0 to turn this off.
- **The replacement.** Each redacted word becomes a randomly picked style, like `` `[REDACTED BY CIA]` `` or `` `[MESSAGE SCRUBBED BY THE CCP]` ``; moderators can edit the list. The bot posts the censored copy through a channel webhook, under the author's server nickname and avatar. A reply starts with a quote line linking the message it replied to. The censored copy never pings anyone.
- **Nothing gets lost.** The bot posts the copy first and deletes the original only once that worked. Long messages are split to fit Discord's 2000-character limit. Without the Manage Webhooks permission, the copy is posted by the bot itself, naming the author. Without Manage Messages, the bot leaves messages alone and says so in its logs.
- **What's never redacted:** code and code blocks, links, mentions, `@everyone`, timestamps and custom emoji. Messages that start with the bypass prefix (`>>`), or that have attachments, stickers or polls, are left alone.

Words match whatever their case or surrounding punctuation (`BOMB!` matches `bomb`, `bombastic` doesn't), and phrases like `dirty bomb` work. A word added with `match:substring` matches inside other words too.

### Tallies

A tally is a named counter with its own words, reaction and leaderboard. When a message contains one of a tally's words, the bot reacts with the tally's emoji and adds one to the author's count. That happens once per message, however many times the word appears. Tallies ignore the bypass prefix. A reaction can be an emoji, a custom server emoji, or a short word spelled in letter emoji (🇧🇦🇩).

Every server starts with the `js` tally, the Programmer ɴᴜʟʟposting "js bad" running joke: anything containing "js" (nodejs, .jsx) gets 🇧🇦🇩, except messages with a link. Moderators can change or delete it, and once deleted it doesn't come back.

## Commands

Everyone can use `/cia status`, `/cia help`, `/cia styles list`, `/tally list` and `/leaderboard`. Everything else needs the **Manage Messages** permission, or being the bot's owner (`CIABOT_ADMIN_ID`).

| Command | What it does |
| --- | --- |
| `/cia status` | Whether the bot is on, its chances, and how many words, styles and tallies there are |
| `/cia pause duration:2h` | Pauses the bot in this server: `30m`, `2h`, `1d 12h` or `forever` |
| `/cia resume` | Ends a pause |
| `/cia set` | Any of: `enabled`, `bypass_prefix`, `base_chance`, `escalation`, `max_chance`, `random_chance`, `random_word_chance` (chances in %) |
| `/cia words add\|remove\|list` | Trigger words, separated by commas; `match:substring` to match inside words |
| `/cia styles add\|remove\|list\|reset` | What redacted words are replaced with |
| `/cia channels allow\|deny\|clear\|list` | With any allowed channels, the bot only acts there. It never acts in denied channels. Threads follow their channel. |
| `/tally create name words reaction` | Optional: `match:substring`, `header` |
| `/tally words-add\|words-remove\|reaction\|header\|cooldown` | Change a tally. With a cooldown, each person counts at most once per that many seconds. |
| `/tally reset\|delete\|list` | Reset clears the counts and keeps the settings |
| `/leaderboard tally` | The top 10, under the tally's header |
| `/cia help` | All of the above |

Pausing or turning the bot off (`/cia set enabled:False`) stops both redaction and tallies in that server.

## Setting up the Discord bot account

1. Create an application and a bot in the [Discord Developer Portal](https://discord.com/developers/applications). Under **Bot**, copy the token (**Reset Token**) and turn on **Message Content Intent**.
2. Invite it to your server with this link, after putting your application ID in it:
   `https://discord.com/oauth2/authorize?client_id=YOUR_APPLICATION_ID&scope=bot+applications.commands&permissions=275415116864`

   That asks for: View Channels, Send Messages, Send Messages in Threads, Read Message History, Manage Messages (to delete originals), Manage Webhooks (to post as the author), Add Reactions and Use External Emojis. It doesn't need Administrator. If the token ever leaked, an Administrator bot would hand over the whole server.

## Running it

The bot only makes outgoing connections, so the machine needs no open ports (other than SSH for you), domain name or static IP. It uses well under 100 MB of RAM. Its state is one SQLite file on a Docker volume.

### On a server: Oracle Cloud, a Raspberry Pi or any VPS

`deploy/setup-server.sh` sets up a Linux machine, and it's safe to run again. It does six things:

- installs Docker and starts it at boot;
- adds a swap file on machines with under 2 GB of RAM;
- creates `.env` the first time;
- starts the bot, using the published image or, if it can't download it, building the image on the machine;
- limits the bot's network access (see below);
- adds a cron job that checks for a new image every 10 minutes and restarts the bot only when there is one.

```sh
git clone https://github.com/nullposters/ciabot.git ~/ciabot
~/ciabot/deploy/setup-server.sh   # creates ~/ciabot/.env, then stops
nano ~/ciabot/.env                # fill it in: see "Environment variables"
~/ciabot/deploy/setup-server.sh   # starts the bot
cd ~/ciabot && docker compose logs -f
```

**Hardening.** The container runs as an unprivileged user on a read-only filesystem, with no Linux capabilities and capped memory and process counts. `deploy/egress-rules.sh` runs as the `ciabot-egress` service and lets the container reach the public internet and DNS, but not:

- private networks;
- other services on the machine;
- the cloud metadata service (169.254.169.254), which on a cloud VM can hand out instance details and credentials.

If bad code ever reached the bot, the worst it could do is misuse the Discord token: reset it in the Developer Portal and redeploy. The setup script checks that Discord stays reachable and turns the rules off again, with a warning, if it doesn't. Set `CIABOT_SKIP_EGRESS=1` to skip them altogether.

**Updates.** Every push to `main` publishes `ghcr.io/nullposters/ciabot:latest`, and every push to `dev` publishes `:dev`, for x86 and ARM. Each image comes with a signed build-provenance attestation showing it was built by this repository's CI. To check one:

```sh
gh attestation verify oci://ghcr.io/nullposters/ciabot:latest --repo nullposters/ciabot
```

By default the server runs whatever was last merged into `main`. To approve each deploy by hand instead, set `CIABOT_IMAGE_TAG=sha-<commit>` in `.env` and change it when you want to update. The cron job then has nothing to update.

> **The published image starts out private.** The first time CI publishes it, GitHub makes the package private, so servers can't download it. Make it public: on GitHub, open the organization's **Packages** tab, then the `ciabot` package, then **Package settings**, then **Change visibility**. Until you do, the setup script builds the image on the server, and the automatic updates don't work.

**A dev bot next to the real one.** Clone the repo a second time into another folder, for example `~/ciabot-dev`, and run its setup script. In that folder's `.env`, set:

- the dev bot's token;
- `CIABOT_IMAGE_TAG=dev`;
- `IS_PRODUCTION=false` and `DEBUG_CHANNEL_ID`;
- `CIABOT_BRIDGE=br-ciabot-dev`.

Each folder gets its own containers, database and cron line.

**Backups.** Take a consistent copy while the bot runs, then copy it out:

```sh
docker compose exec ciabot python -c "import sqlite3; sqlite3.connect('/data/ciabot.db').backup(sqlite3.connect('/data/backup.db'))"
docker compose cp ciabot:/data/backup.db ./ciabot-backup.db
```

To restore: `docker compose stop`, then `docker compose cp ./ciabot-backup.db ciabot:/data/ciabot.db`, then `docker compose start`.

#### Oracle Cloud notes

- **Shape.** Either Always Free shape works: `VM.Standard.A1.Flex` (ARM; 1 OCPU and 6 GB is plenty) or `VM.Standard.E2.1.Micro` (x86, 1 GB). If A1 says it's out of capacity, try another availability domain or use the Micro.
- **Image.** Use **Canonical Ubuntu 24.04**. Docker's install script doesn't support Oracle Linux. The login user is `ubuntu`: `ssh ubuntu@<public IP>`.
- **Networking.** Leave the default security list as it is (SSH only). The bot needs no inbound rules.
- **Idle reclamation.** At the time of writing, Oracle can reclaim Always Free instances that sit nearly idle for a week, and a Discord bot is nearly idle. Upgrading the account to Pay As You Go removes that risk, and Always Free resources stay free. Check Oracle's current policy.

#### Raspberry Pi notes

You need a Pi 3, 4, 5 or Zero 2 W running the **64-bit** Raspberry Pi OS (Lite is enough). The steps are the same as for Oracle Cloud.

### On your own computer, for development

```sh
python -m venv .venv && . .venv/bin/activate
pip install -r requirements-dev.txt
python -m ciabot          # reads .env; the database goes to data/ciabot.db

pytest                    # tests
ruff check . && ruff format .
```

You can also run `docker compose up --build`, which builds the image from your checkout. Use a separate test bot and a test server for development.

## Environment variables

| Variable | Required | Meaning |
| --- | --- | --- |
| `CIABOT_TOKEN` | yes | The bot account's token (`DISCORD_TOKEN` also works) |
| `CIABOT_ADMIN_ID` | no | Your Discord user ID; you can use every command in every server |
| `CIABOT_GUILD_ID` | no | One server's ID, so slash commands appear there at once instead of within an hour (`CIABOT_DEV_GUILD_ID` also works) |
| `IS_PRODUCTION` | no | `true` (default) or `false` |
| `DEBUG_CHANNEL_ID` | when `IS_PRODUCTION=false` | The only channel a test bot acts in |
| `LOG_DESTINATION`, `LOG_PORT` | no | A syslog server (for example Papertrail) to send logs to, as well as stdout |
| `CIABOT_IMAGE_TAG` | no | `latest` (default), `dev`, or `sha-<commit>` to pin one build |
| `CIABOT_BRIDGE` | no | The Docker bridge name; only change it for a second copy of the bot on the same machine |
| `CIABOT_DB` | no | Where the database lives; the Docker image sets `/data/ciabot.db` |

To copy a user, server or channel ID, turn on **Developer Mode** in Discord (User Settings, then Advanced), then right-click it and choose **Copy ID**.

## ɴᴜʟʟposting

If you've somehow stumbled across this bot outside our little developer community, join us on [Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting) or on our [Discord server](https://discord.gg/nullclub).

## License

This code is open sourced under the [MIT license](LICENSE).
