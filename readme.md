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
| `/change-selected-chance <percent>` | Chance that any message is picked |
| `/change-redacted-chance <percent>` | Chance that each word of a picked message is redacted |
| `/change-trigger-word-chance <percent>` | Chance that each trigger word is redacted |
| `/add-trigger-words`, `/remove-trigger-words` | Words separated by spaces or commas |
| `/add-channels-to-blacklist`, `/remove-channels-from-blacklist` | Channel IDs or #mentions |
| `/add-channels-to-whitelist`, `/remove-channels-from-whitelist` | When the whitelist isn't empty, the bot only redacts there |
| `/change-bypass-prefix <prefix>` | |
| `/change-debug-channel-id <channel>` | The only channel a non-production bot acts in |
| `/read-json` | Reloads the settings file after you edit it by hand |
| `/show-values`, `/help` | |

Settings are saved to `/data/settings.json` inside the container, on a Docker volume, so they survive restarts and updates.

## Setting up the Discord bot account

1. Create an application and a bot in the [Discord Developer Portal](https://discord.com/developers/applications). Copy its token.
2. Under **Bot**, turn on **Message Content Intent**.
3. Invite it with the `bot` and `applications.commands` scopes, and with these permissions: View Channels, Send Messages, Send Messages in Threads, Manage Messages, Add Reactions and Read Message History. It doesn't need Administrator.

## Running it

Copy `.env.template` to `.env` and fill it in. You need at least `CIABOT_TOKEN`.

### On a Raspberry Pi (recommended: free, and it's all the bot needs)

The bot makes only outgoing connections to Discord, so it runs fine on a home network: no port forwarding, domain name or static IP. It uses well under 100 MB of RAM.

You need a Raspberry Pi 3, 4, 5 or Zero 2 W running the **64-bit** Raspberry Pi OS (Lite is enough).

```sh
# 1. Install Docker
curl -fsSL https://get.docker.com | sh
sudo usermod -aG docker $USER   # then log out and back in

# 2. Get the compose file and fill in .env
git clone https://github.com/nullposters/ciabot.git ~/ciabot
cd ~/ciabot
cp .env.template .env
nano .env

# 3. Start it
docker compose pull
docker compose up -d
docker compose logs -f
```

**Automatic updates.** Every push to `main` publishes a new image to `ghcr.io/nullposters/ciabot:latest`, and every push to `dev` publishes `:dev`. To have the Pi pick up new versions by itself, add this line with `crontab -e`:

```
*/10 * * * * /home/pi/ciabot/deploy/update.sh >> /home/pi/ciabot-update.log 2>&1
```

Use your own home folder in place of `/home/pi`. The script restarts the bot only when the image has changed.

**A dev bot next to the real one.** Clone the repo a second time into another folder, for example `~/ciabot-dev`. In that folder's `.env`, use the dev bot's token and set `CIABOT_IMAGE_TAG=dev`, `IS_PRODUCTION=false` and `DEBUG_CHANNEL_ID`. Give it its own cron line. Each folder gets its own containers and settings volume.

> The first time CI publishes the image, GitHub makes the package private. Either make it public (on GitHub: the organization's **Packages** page, then the package's settings), or run `docker login ghcr.io` on the Pi with a token that has the `read:packages` scope.

### Other cheap places to run it

- **A free cloud VM:** Oracle Cloud's Always Free ARM VMs or Google Cloud's free e2-micro. Same steps as for the Pi. Check the providers' current free-tier terms first.
- **Any small VPS** from a few dollars a month. Again the same steps.

The bot keeps its state in one small file, so it doesn't need a database or a managed platform.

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

## ɴᴜʟʟposting

If you've somehow stumbled across this bot outside our little developer community, join us on [Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting) or on our [Discord server](https://discord.gg/nullclub).

## License

This code is open sourced under the [MIT license](LICENSE).
