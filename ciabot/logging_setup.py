"""Logs go to stdout (so `docker logs` shows them) and, optionally, to a syslog server."""

from __future__ import annotations

import logging
import socket
import sys
from logging.handlers import SysLogHandler

from .config import Config


def setup_logging(config: Config) -> None:
    root = logging.getLogger()
    root.setLevel(logging.INFO)

    console = logging.StreamHandler(sys.stdout)
    console.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(name)s: %(message)s"))
    root.addHandler(console)

    if config.log_destination:
        syslog = SysLogHandler(address=(config.log_destination, config.log_port), facility=SysLogHandler.LOG_USER)
        hostname = socket.gethostname()
        syslog.setFormatter(
            logging.Formatter(f"%(asctime)s {hostname} ciabot: %(levelname)s %(message)s", datefmt="%b %d %H:%M:%S")
        )
        root.addHandler(syslog)
