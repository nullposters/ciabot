"""Starts the bot: python -m ciabot"""

from __future__ import annotations

import asyncio
import logging
import signal
import sys

import discord
from dotenv import load_dotenv

from .announce import build_command
from .bot import CiaBot
from .config import Config, ConfigError, db_path_from_env
from .logging_setup import setup_logging
from .media import video_command
from .store import Store
from .tool_limits import hide_process

logger = logging.getLogger("ciabot")


async def run(config: Config, store: Store) -> None:
    bot = CiaBot(config, store)
    loop = asyncio.get_running_loop()
    stopping = asyncio.Event()

    def stop() -> None:
        if stopping.is_set():
            # A second signal: stop waiting for a clean shutdown.
            raise SystemExit(1)
        logger.info("Shutting down")
        stopping.set()
        loop.create_task(bot.close())

    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, stop)

    async with bot:
        await bot.start(config.token)


def main() -> int:
    if why := hide_process():
        print(f"ciabot: hide the process: {why}", file=sys.stderr)
    load_dotenv()
    if sys.argv[1:2] == ["video"]:
        # python -m ciabot video [--limit MiB] <link>: checks a link's video upload without Discord.
        return video_command(sys.argv[2:])
    if sys.argv[1:] == ["build"]:
        # python -m ciabot build: the build this is, and what the bot would announce for it.
        return build_command(db_path_from_env())
    try:
        config = Config.from_env()
    except ConfigError as e:
        print(f"Configuration error: {e}", file=sys.stderr)
        return 2

    setup_logging(config)
    logger.info("Starting: %r", config)
    try:
        store = Store(config.db_path)
    except Exception:
        logger.exception("Could not open the database at %s", config.db_path)
        return 1

    try:
        asyncio.run(run(config, store))
    except discord.LoginFailure:
        logger.error("Discord rejected the token. Check CIABOT_TOKEN.")
        return 1
    except discord.PrivilegedIntentsRequired:
        logger.error("Turn on the Message Content Intent for the bot in the Discord Developer Portal.")
        return 1
    finally:
        store.close()
    logger.info("Bye")
    return 0


if __name__ == "__main__":
    sys.exit(main())
