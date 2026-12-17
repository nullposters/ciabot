"""Dossier assessments written by a language model through OpenRouter (Python only, not in the spec
yet: #160).

The bot's operator turns this on with an OpenRouter key (CIABOT_OPENROUTER_KEY), and may limit which
models mods can pick (CIABOT_OPENROUTER_MODELS). Mods pick a model with /cia-admin dossiers model.
The model only writes a file's assessment, from the file's totals (see facts): no message text,
names, user IDs or channel IDs are sent. Anything that goes wrong falls back to the template's
assessment, so a file always shows.
"""

from __future__ import annotations

import asyncio
import json
import logging
import math
import re
import time
from collections import OrderedDict
from collections.abc import Callable, Sequence
from typing import Any

import aiohttp

logger = logging.getLogger(__name__)

API = "https://openrouter.ai/api/v1"
# How long the list of models is kept before it's fetched again, in seconds.
MODELS_TTL = 3600
# How long a request may take, in seconds. A file is shown with the template's assessment after it.
TIMEOUT = 20
# How long autocomplete waits for the list of models (Discord gives it 3 seconds in all).
AUTOCOMPLETE_TIMEOUT = 2.5
MAX_TOKENS = 300
# The longest assessment kept, in characters; longer ones are cut at a word.
MAX_LENGTH = 600
# How many assessments are kept, so viewing a file again doesn't ask the model again.
CACHE_SIZE = 500
MAX_MODEL_LENGTH = 100
# OpenRouter's model IDs, like "anthropic/claude-haiku" or "meta-llama/llama-3.1-8b-instruct:free".
MODEL_ID = re.compile(r"[A-Za-z0-9._:/@+-]{1,100}")
# Mentions of users, roles and channels, which the model never gets and shouldn't make up.
MENTION = re.compile(r"<(?:@[!&]?|#)\d+>|@(?:everyone|here)\b")

SYSTEM_PROMPT = (
    "You write the assessment line of a joke intelligence file that a Discord bot keeps on server members "
    "who asked for one, in the deadpan voice of a spy agency. You get the subject's activity totals as JSON. "
    "Write one to three short sentences, at most 60 words, as plain text: no Markdown, headings, lists or "
    "quotes. Base every claim on the totals and make up no facts, names or events; you don't know the "
    "subject's name. Keep it playful, never insulting, and don't mention the threat level or the clearance, "
    "which the file shows separately."
)


class AssessorError(Exception):
    """OpenRouter couldn't be reached, or answered with something unusable."""


def model_problems(model: str) -> list[str]:
    """Problems with a stored dossier_model: "" (the template) or an OpenRouter model ID."""
    if model and not MODEL_ID.fullmatch(model):
        return [f"the dossier model must be an OpenRouter model ID of at most {MAX_MODEL_LENGTH} characters"]
    return []


def clean(text: str) -> str:
    """The model's answer as one line of plain text, without mentions, cut to MAX_LENGTH."""
    text = MENTION.sub("", text)
    text = " ".join(text.replace("**", "").replace("__", "").split()).strip().strip('"').strip()
    if len(text) > MAX_LENGTH:
        cut = text[:MAX_LENGTH].rsplit(" ", 1)[0]
        text = cut.rstrip(",;:") + "…"
    return text


class Assessor:
    """Talks to OpenRouter with the operator's key. session makes the HTTP session, and clock tells
    the time, so tests can replace both."""

    def __init__(
        self,
        key: str,
        allowed: Sequence[str] = (),
        *,
        session: Callable[[], aiohttp.ClientSession] | None = None,
        clock: Callable[[], float] = time.monotonic,
    ):
        self._key = key
        self.allowed = tuple(allowed)
        self._session = session or (lambda: aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=TIMEOUT)))
        self._clock = clock
        # Read only after the first fetch, which _fetched_at makes due at once.
        self._models: list[str] = []  # pragma: no mutate
        self._fetched_at = -math.inf  # never
        self._lock = asyncio.Lock()
        self._cache: OrderedDict[tuple[str, str], str] = OrderedDict()

    def __repr__(self) -> str:
        # Never the key.
        return f"Assessor(allowed={self.allowed!r})"

    async def models(self) -> list[str]:
        """The models mods can pick: OpenRouter's, limited to the allowed ones when the operator
        listed some. Kept for MODELS_TTL. Raises AssessorError when the list can't be fetched."""
        async with self._lock:
            if self._clock() - self._fetched_at > MODELS_TTL:
                listed = await self._fetch_models()
                self._models = [m for m in listed if m in self.allowed] if self.allowed else listed
                self._fetched_at = self._clock()
            return list(self._models)

    async def _fetch_models(self) -> list[str]:
        try:
            async with self._session() as session, session.get(f"{API}/models", headers=self._headers()) as resp:
                if resp.status != 200:
                    raise AssessorError(f"OpenRouter answered {resp.status} for the list of models")
                body = await resp.json()
        except (aiohttp.ClientError, TimeoutError, ValueError) as e:
            raise AssessorError(f"couldn't get OpenRouter's list of models: {e}") from e
        try:
            return sorted(str(m["id"]) for m in body["data"] if MODEL_ID.fullmatch(str(m["id"])))
        except (KeyError, TypeError) as e:
            raise AssessorError("OpenRouter's list of models isn't in the expected shape") from e

    async def choices(self, current: str) -> list[str]:
        """Up to 25 models containing current, for autocomplete. Never raises: without the list it
        offers the allowed models, if any."""
        try:
            listed = await asyncio.wait_for(self.models(), AUTOCOMPLETE_TIMEOUT)
        except (AssessorError, TimeoutError):
            listed = list(self.allowed)
        current = current.strip().lower()
        return [m for m in listed if current in m.lower()][:25]

    async def check(self, model: str) -> str | None:
        """Why mods can't pick model, or None when they can."""
        if problems := model_problems(model):
            return problems[0]
        try:
            listed = await self.models()
        except AssessorError as e:
            logger.warning(str(e))
            if self.allowed:
                listed = list(self.allowed)
            else:
                return "OpenRouter couldn't be reached to check the model. Try again in a bit."
        if model not in listed:
            if self.allowed:
                return f"`{model}` isn't one of the models the bot's operator allows: {', '.join(self.allowed)}."
            return f"OpenRouter has no model `{model}`. Pick one from the list as you type."
        return None

    async def assess(self, model: str, facts: dict[str, Any]) -> str | None:
        """The model's assessment for a file's facts, or None when it couldn't write one. The same
        facts get the same text back without asking again."""
        key = (model, json.dumps(facts, sort_keys=True))
        if key in self._cache:
            self._cache.move_to_end(key)
            return self._cache[key]
        payload = {
            "model": model,
            "max_tokens": MAX_TOKENS,
            "messages": [
                {"role": "system", "content": SYSTEM_PROMPT},
                {"role": "user", "content": json.dumps(facts)},
            ],
        }
        try:
            async with (
                self._session() as session,
                session.post(f"{API}/chat/completions", json=payload, headers=self._headers()) as resp,
            ):
                if resp.status != 200:
                    logger.warning("OpenRouter answered %s for a dossier with %s", resp.status, model)
                    return None
                body = await resp.json()
        except (aiohttp.ClientError, TimeoutError, ValueError) as e:
            logger.warning("OpenRouter couldn't write a dossier with %s: %s", model, e)
            return None
        try:
            text = clean(str(body["choices"][0]["message"]["content"] or ""))
        except (KeyError, IndexError, TypeError):
            logger.warning("OpenRouter's answer for a dossier with %s isn't in the expected shape", model)
            return None
        if not text:
            return None
        self._cache[key] = text
        while len(self._cache) > CACHE_SIZE:
            del self._cache[next(iter(self._cache))]  # the least recently used
        return text

    def _headers(self) -> dict[str, str]:
        # X-Title names the app on OpenRouter's activity page; a generic name, nothing about the server.
        return {"Authorization": f"Bearer {self._key}", "X-Title": "ciabot"}
