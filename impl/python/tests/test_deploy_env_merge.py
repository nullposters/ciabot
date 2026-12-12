"""deploy/env-merge.sh: new settings from .env.template reach an existing .env."""

import re
import subprocess
from pathlib import Path

ROOT = Path(__file__).parent.parent
SCRIPT = ROOT / "deploy" / "env-merge.sh"

TEMPLATE = """\
# Copy this file to .env and fill it in.

# Required: the token.
CIABOT_TOKEN=

# Optional: a channel.
# Second comment line.
CIABOT_ANNOUNCE_CHANNEL_ID=

# Two settings in one block.
LOG_DESTINATION=
LOG_PORT=

# Off unless set.
# CIABOT_OPENROUTER_KEY=
"""


def merge(tmp_path: Path, env: str, template: str = TEMPLATE) -> tuple[list[str], str]:
    (tmp_path / "template").write_text(template)
    (tmp_path / ".env").write_text(env)
    out = subprocess.run(
        [str(SCRIPT), str(tmp_path / "template"), str(tmp_path / ".env")], check=True, capture_output=True, text=True
    )
    return out.stdout.split(), (tmp_path / ".env").read_text()


def added_part(text: str) -> str:
    return text.split("settings that are new since this file was made.\n", 1)[1]


def test_adds_whats_missing_with_its_comments(tmp_path):
    names, text = merge(tmp_path, "CIABOT_TOKEN=secret\nLOG_PORT=601\n")
    assert names == ["CIABOT_ANNOUNCE_CHANNEL_ID", "LOG_DESTINATION", "CIABOT_OPENROUTER_KEY"]
    assert text.startswith("CIABOT_TOKEN=secret\nLOG_PORT=601\n\n# Added by deploy/setup-server.sh on ")
    assert added_part(text) == (
        "# Optional: a channel.\n# Second comment line.\nCIABOT_ANNOUNCE_CHANNEL_ID=\n\n"
        "# Two settings in one block.\nLOG_DESTINATION=\n\n"
        "# Off unless set.\n# CIABOT_OPENROUTER_KEY=\n"
    )


def test_commented_out_counts_as_present(tmp_path):
    names, _ = merge(
        tmp_path,
        "CIABOT_TOKEN=x\n#CIABOT_ANNOUNCE_CHANNEL_ID=1\n  # LOG_DESTINATION=\nLOG_PORT=\nCIABOT_OPENROUTER_KEY=k\n",
    )
    assert names == []


def test_nothing_missing_changes_nothing(tmp_path):
    env = TEMPLATE.replace("CIABOT_TOKEN=", "CIABOT_TOKEN=secret")
    names, text = merge(tmp_path, env)
    assert names == [] and text == env


def test_a_second_run_adds_nothing(tmp_path):
    merge(tmp_path, "CIABOT_TOKEN=x")  # no newline at the end
    first = (tmp_path / ".env").read_text()
    assert first.startswith("CIABOT_TOKEN=x\n\n# Added")
    names, text = merge(tmp_path, first)
    assert names == [] and text == first


def test_values_already_set_are_kept(tmp_path):
    _, text = merge(tmp_path, "CIABOT_TOKEN=secret=with=equals\nCIABOT_ANNOUNCE_CHANNEL_ID=42\n")
    assert "CIABOT_TOKEN=secret=with=equals\nCIABOT_ANNOUNCE_CHANNEL_ID=42\n" in text
    assert text.count("CIABOT_ANNOUNCE_CHANNEL_ID") == 1 and text.count("CIABOT_TOKEN") == 1


def test_the_real_template_onto_an_env_made_before_the_announcement(tmp_path):
    template = (ROOT / ".env.template").read_text()
    old = re.sub(r"\n# Optional: a channel ID\..*?CIABOT_ANNOUNCE_CHANNEL_ID=\n", "\n", template, flags=re.S)
    assert "CIABOT_ANNOUNCE_CHANNEL_ID" not in old
    names, text = merge(tmp_path, old.replace("CIABOT_TOKEN=", "CIABOT_TOKEN=secret"), template)
    assert names == ["CIABOT_ANNOUNCE_CHANNEL_ID"]
    assert added_part(text).endswith("CIABOT_ANNOUNCE_CHANNEL_ID=\n")


def test_every_template_setting_is_documented():
    template = (ROOT / ".env.template").read_text()
    names = re.findall(r"^[#\s]*([A-Z_][A-Z0-9_]*)=", template, flags=re.M)
    readme = (ROOT / "README.md").read_text()
    table = readme.split("## Environment variables", 1)[1].split("\n## ", 1)[0]
    assert names and [n for n in names if f"`{n}`" not in table] == []
