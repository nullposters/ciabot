#!/bin/sh
# discord.py needs audioop-lts on Python 3.13. PyPI only ships CPython wheels.
set -eu

wheel_dir=${1:?usage: build-audioop.sh WHEEL_DIR}
mkdir -p "$wheel_dir"
wheel_dir=$(cd "$wheel_dir" && pwd)
build_dir=$(mktemp -d "${TMPDIR:-/tmp}/ciabot-audioop.XXXXXXXX")
trap 'rm -rf "$build_dir"' EXIT
trap 'exit 1' HUP INT TERM
cd "$build_dir"

archive=audioop_lts-0.2.2.tar.gz
curl -fsSLo "$archive" "https://files.pythonhosted.org/packages/38/53/946db57842a50b2da2e0c1e34bd37f36f5aadba1a929a3971c5d7841dbca/$archive"
elide python -c '
import hashlib
import sys
from pathlib import Path

expected = "64d0c62d88e67b98a1a5e71987b7aa7b5bcffc7dcee65b635823dbdd0a8dbbd0"
if hashlib.sha256(Path(sys.argv[1]).read_bytes()).hexdigest() != expected:
    sys.exit("audioop-lts source checksum mismatch")
' "$archive"
tar -xzf "$archive"
cd audioop_lts-0.2.2

# Run the package's PEP 517 backend on the same interpreter that loads the wheel.
elide uv install setuptools==84.2.1
CC='elide cc --' elide --allow-env=PATH,CC,SDKROOT python -c '
import sys
from setuptools.build_meta import build_wheel

build_wheel(sys.argv[1])
' "$wheel_dir"
