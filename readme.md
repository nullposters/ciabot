# CIABot

A Python [discord.py](https://discordpy.readthedocs.io/) bot, and the glowiest bot in all of Discord. It randomly redacts your messages, reacts to messages, ~~and props up based puppet dictators in South American countries~~.

## What it does

- **Redaction.** Each message has a small chance (the *selection chance*, 0.5% by default) of being picked. In a picked message, each word is redacted with the *redaction chance* (8%), and at least one word always is. Messages with a *trigger word* are always redacted: each trigger word with the *trigger word chance* (10%). The bot posts the redacted copy, then deletes the original. If the copy can't be posted, the original stays.
- **Skipped messages.** The bot leaves these alone: messages that start with the bypass prefix (`>>` by default), messages with attachments or stickers, messages from other bots, and DMs. It also skips channels on the blacklist and, when a whitelist is set, channels not on it. A thread follows its parent channel's settings.
- **Reactions.** Messages that mention JS get a 🇧🇦🇩 reaction.

## Commands

Everyone can use `/help` and `/show-values`. The other commands need one of these: the Manage Messages or Administrator permission, a role with the word "Mod", "Mods", "Moderator" or "Moderators" in its name, or being the bot's owner (`CIABOT_ADMIN_ID`).

| Command | What it does |
| --- | --- |
| `/bot-timeout <minutes>` | Pauses the bot for 5 to 360 minutes |
| `/end-timeout` | Ends the pause |
| `/set-selected-chance <percent>` | Chance that any message is picked |
| `/set-redacted-chance <percent>` | Chance that each word of a picked message is redacted |
| `/set-trigger-word-chance <percent>` | Chance that each trigger word is redacted |
| `/add-trigger-words`, `/remove-trigger-words` | Words separated by spaces or commas |
| `/add-channels-to-blacklist`, `/remove-channels-from-blacklist` | Channel IDs or #mentions |
| `/add-channels-to-whitelist`, `/remove-channels-from-whitelist` | When the whitelist isn't empty, the bot only redacts there |
| `/set-bypass-prefix <prefix>` | |
| `/set-debug-channel-id <channel>` | The only channel a non-production bot acts in |
| `/read-json` | Reloads the settings file after you edit it by hand |
| `/show-values`, `/help` | |

Settings are saved to `/data/settings.json` inside the container, on a Docker volume, so they survive restarts and updates.

## Setting up the Discord bot account

1. Create an application and a bot in the [Discord Developer Portal](https://discord.com/developers/applications). Copy its token.
2. Under **Bot**, turn on **Message Content Intent**.
3. Invite it with the `bot` and `applications.commands` scopes, and with these permissions: View Channels, Send Messages, Send Messages in Threads, Manage Messages, Add Reactions and Read Message History. It doesn't need Administrator.

## Running it

The bot only makes outgoing connections to Discord, so the machine needs no open ports (other than SSH for you), domain name or static IP. It uses well under 100 MB of RAM and keeps its state in one small file, so it needs no database either.

### On a server: Oracle Cloud, a Raspberry Pi or any VPS

`deploy/setup-server.sh` sets up a Linux machine and is safe to run again. It does five things:

- installs Docker and starts it at boot, so the bot comes back after a reboot;
- adds a swap file on machines with under 2 GB of RAM;
- creates `.env` from the template the first time;
- starts the bot, using the published image or, if it can't download it, building the image on the machine;
- adds a cron job that checks for a new image every 10 minutes (`deploy/update.sh`), and restarts the bot only when there is one.

```sh
git clone https://github.com/nullposters/ciabot.git ~/ciabot
~/ciabot/deploy/setup-server.sh   # creates ~/ciabot/.env, then stops
nano ~/ciabot/.env                # fill it in: see "Environment variables" below
~/ciabot/deploy/setup-server.sh   # starts the bot
cd ~/ciabot && docker compose logs -f
```

Every push to `main` publishes `ghcr.io/nullposters/ciabot:latest`, and every push to `dev` publishes `:dev`, for both x86 and ARM.

> **The published image starts out private.** The first time CI publishes it, GitHub makes the package private, so servers can't download it. Make it public: on GitHub, open the organization's **Packages** tab, then the `ciabot` package, then **Package settings**, then **Change visibility**. Until you do, the setup script builds the image on the server, and the automatic updates won't work.

**A dev bot next to the real one.** Clone the repo a second time into another folder, for example `~/ciabot-dev`, and run its setup script. In that folder's `.env`, use the dev bot's token and set `CIABOT_IMAGE_TAG=dev`, `IS_PRODUCTION=false` and `DEBUG_CHANNEL_ID`. Each folder gets its own containers, settings and cron line.

**Backing up the settings:** `docker compose cp ciabot:/data/settings.json ./settings-backup.json`. To restore, copy the file the other way and run `/read-json` in Discord.

#### Oracle Cloud notes

- **Shape.** Either Always Free shape works: `VM.Standard.A1.Flex` (ARM; 1 OCPU and 6 GB is plenty) or `VM.Standard.E2.1.Micro` (x86, 1 GB). If A1 says it's out of capacity, try another availability domain or use the Micro.
- **Image.** Use **Canonical Ubuntu 24.04**. Docker's install script doesn't support Oracle Linux. The login user is `ubuntu`: `ssh ubuntu@<public IP>`.
- **Networking.** Leave the default security list as it is (SSH only). The bot needs no inbound rules.
- **Idle reclamation.** At the time of writing, Oracle can reclaim Always Free instances that sit nearly idle for a week, and a Discord bot is nearly idle. Upgrading the account to Pay As You Go removes that risk, and Always Free resources stay free. Check Oracle's current policy.

#### Raspberry Pi notes

You need a Pi 3, 4, 5 or Zero 2 W running the **64-bit** Raspberry Pi OS (Lite is enough). The steps are the same as for Oracle Cloud.

### Other cheap places to run it

- **Google Cloud's free e2-micro VM.** Check its current free-tier terms first.
- **Any small VPS,** from a few dollars a month.

Both use the same steps as above.

### On your own computer, for development

```sh
python -m venv .venv && . .venv/bin/activate
pip install -r requirements-dev.txt
python -m ciabot          # reads .env; settings go to data/settings.json

pytest                    # tests
ruff check . && ruff format .
```

You can also run `docker compose up --build`, which builds the image from your checkout.

## Environment variables

| Variable | Required | Meaning |
| --- | --- | --- |
| `CIABOT_TOKEN` | yes | The bot account's token |
| `CIABOT_ADMIN_ID` | no | Your Discord user ID; you can always use every command |
| `CIABOT_GUILD_ID` | no | Your server's ID, so slash commands appear at once instead of within an hour |
| `IS_PRODUCTION` | no | `true` (default) or `false` |
| `DEBUG_CHANNEL_ID` | when `IS_PRODUCTION=false` | The only channel a non-production bot acts in |
| `LOG_DESTINATION`, `LOG_PORT` | no | A syslog server (for example Papertrail) to send logs to, in addition to stdout |
| `CIABOT_IMAGE_TAG` | no | `latest` (default) or `dev`; used by `docker-compose.yml` |
| `CIABOT_SETTINGS_PATH` | no | Where to save settings; the Docker image sets `/data/settings.json` |

To copy a user, server or channel ID, turn on **Developer Mode** in Discord (User Settings, then Advanced), then right-click it and choose **Copy ID**.

## ɴᴜʟʟposting

If you've somehow stumbled across this bot outside our little developer community, join us on [Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting) or on our [Discord server](https://discord.gg/nullclub).

## License

This code is open sourced under the [MIT license](LICENSE).
