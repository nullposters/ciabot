"""Starts the bot: python -m ciabot"""

from __future__ import annotations

import logging
import sys

from dotenv import load_dotenv

from .bot import CiaBot
from .config import Config, ConfigError
from .logging_setup import setup_logging
from .settings import SettingsStore


def main() -> int:
    load_dotenv()
    try:
        config = Config.from_env()
    except ConfigError as e:
        print(f"Configuration error: {e}", file=sys.stderr)
        return 2

    setup_logging(config)
    store = SettingsStore(config.settings_path)
    store.load()

    if not config.is_production:
        logging.getLogger(__name__).info("Not production: only acting in channel %s", config.debug_channel_id)

    CiaBot(config, store).run(config.token, log_handler=None)
    return 0


if __name__ == "__main__":
    sys.exit(main())
