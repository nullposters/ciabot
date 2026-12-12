"""Topics (spec/SPEC.md section 11): a small local text-embedding model that finds a message's key
words, for keyword redaction, and scores messages against tally topics and dossier interests.

The model is optional (requirements-topics.txt). Everything here except load() works with any
function that turns texts into vectors, so the tests use a fake one and need no model.
"""

from __future__ import annotations

import logging
import math
from collections import OrderedDict
from collections.abc import Sequence
from pathlib import Path
from typing import Protocol

from .matching import is_word_char, lower, word_spans

logger = logging.getLogger(__name__)

DEFAULT_MODEL = "sentence-transformers/all-MiniLM-L6-v2"
# A message needs at least this many words to be scored against topics: "lol" or "same" says
# nothing about a topic, and short texts score noisily.
MIN_TOPIC_WORDS = 2
# A keyword needs at least this many letters.
MIN_KEYWORD_LETTERS = 3
MAX_CACHED = 4096

# Words that are never a message's key word, whatever the model thinks: function words and chat
# filler (spec 11.3). Compared with keys: lowercased, with ’ read as '.
_STOPWORDS = """
    a about above after again against all also am an and any are aren't as at be because been before
    being below between both but by can can't cannot could couldn't did didn't do does doesn't doing don't
    down during each few for from further get gets getting got gonna gotta had hadn't has hasn't have
    haven't having he he'd he'll he's her here here's hers herself him himself his how how's i i'd i'll
    i'm i've if in into is isn't it it's its itself just let's like me more most much must mustn't my
    myself no nor not now of off on once only or other ought our ours ourselves out over own same
    shan't she she'd she'll she's should shouldn't so some such than that that's the their theirs them
    themselves then there there's these they they'd they'll they're they've this those through to too
    under until up us very was wasn't we we'd we'll we're we've were weren't what what's when when's
    where where's which while who who's whom why why's will with won't would wouldn't you you'd you'll
    you're you've your yours yourself yourselves yeah yes yep nope nah okay ok lol lmao lmfao rofl omg
    wtf idk imo imho tbh ngl fr btw rn smh haha hahaha hehe uh um hmm oh ah wow really actually literally
    thing things stuff something anything everything nothing someone anyone everyone guys dude bro
    one two still even ever never always maybe probably though thanks thank please sure right well
    good bad new old know think want wanna need make made say said see saw look going come came
    today tomorrow yesterday tonight time day week year im ive dont cant wont didnt doesnt isnt thats
"""
STOPWORDS = frozenset(_STOPWORDS.split())


class Embed(Protocol):
    def __call__(self, texts: Sequence[str], /) -> list[list[float]]: ...


def _unit(vector: Sequence[float]) -> list[float]:
    norm = math.sqrt(sum(x * x for x in vector)) or 1.0
    return [x / norm for x in vector]


def _dot(a: Sequence[float], b: Sequence[float]) -> float:
    return sum(x * y for x, y in zip(a, b, strict=True))


def plain_text(text: str) -> str:
    """The message's words joined by single spaces, so without code, links, mentions, timestamps
    and custom emoji: what the model reads (spec 11.2)."""
    return " ".join(text[start:end] for start, end in word_spans(text))


def scorable(text: str) -> bool:
    """Whether a message has enough words to be scored on topics (spec 11.2)."""
    return len(word_spans(text)) >= MIN_TOPIC_WORDS


def _core(text: str, start: int, end: int) -> tuple[int, int]:
    """A word run without the punctuation around it: "(pizza!)" -> "pizza"."""
    while start < end and not is_word_char(text[start]):
        start += 1
    while end > start and not is_word_char(text[end - 1]):
        end -= 1
    return start, end


def candidates(text: str) -> dict[str, list[tuple[int, int]]]:
    """The words that could be a message's key word (spec 11.3), by key, each with where it appears,
    in order of first appearance. Masked text never counts, and neither do stopwords or words with
    fewer than three letters."""
    found: dict[str, list[tuple[int, int]]] = {}
    for start, end in word_spans(text):
        start, end = _core(text, start, end)
        word = lower(text[start:end]).replace("’", "'")
        if sum(c.isalpha() for c in word) < MIN_KEYWORD_LETTERS or word in STOPWORDS:
            continue
        found.setdefault(word, []).append((start, end))
    return found


class Topics:
    """Keywords and topic scores from an embedding function. Thread-safe enough for one event loop
    and its worker threads: the cache only ever gains complete entries."""

    def __init__(self, embed: Embed) -> None:
        self._embed = embed
        self._cache: OrderedDict[str, list[float]] = OrderedDict()

    def vectors(self, texts: Sequence[str]) -> list[list[float]]:
        """Unit vectors for texts, from the cache where possible."""
        missing = list(dict.fromkeys(t for t in texts if t not in self._cache))
        if missing:
            for text, vector in zip(missing, self._embed(missing), strict=True):
                self._cache[text] = _unit(vector)
            while len(self._cache) > MAX_CACHED:
                self._cache.popitem(last=False)
        return [self._cache[t] if t in self._cache else _unit(self._embed([t])[0]) for t in texts]

    def keywords(self, text: str) -> list[list[tuple[int, int]]]:
        """The message's candidate words, most important first: closest in meaning to the whole
        message. Each entry is every place that word appears. Empty when there's no candidate."""
        found = candidates(text)
        if not found:
            return []
        words = list(found)
        message, *vectors = self.vectors([plain_text(text), *words])
        scores = {word: _dot(message, v) for word, v in zip(words, vectors, strict=True)}
        # Ties go to the word that appears first.
        ranked = sorted(words, key=lambda w: -scores[w])
        return [found[w] for w in ranked]

    def scores(self, text: str, topics: Sequence[Sequence[str]]) -> list[float] | None:
        """How close the message is to each topic, from -1 to 1: its best match among the topic's
        examples. None when the message is too short to say."""
        if not scorable(text):
            return None
        plain = plain_text(text)
        examples = [e for topic in topics for e in topic]
        message, *vectors = self.vectors([plain, *examples])
        by_example = dict(zip(examples, vectors, strict=True))
        return [max((_dot(message, by_example[e]) for e in topic), default=-1.0) for topic in topics]


def load(model: str, cache_dir: Path, threads: int = 2) -> Topics | None:
    """Loads the embedding model, downloading it into cache_dir the first time. None when the optional
    dependencies aren't installed or the model can't be loaded; the bot then works without topics."""
    try:
        from fastembed import TextEmbedding  # ty: ignore[import-not-found] (optional topics dependency)
    except ImportError:
        logger.info("Topics are off: install requirements-topics.txt to use keyword redaction and topic tallies")
        return None
    try:
        engine = TextEmbedding(model, cache_dir=str(cache_dir), threads=threads)
    except Exception:
        logger.exception("Topics are off: could not load the model %s", model)
        return None

    def embed(texts: Sequence[str]) -> list[list[float]]:
        return [[float(x) for x in v] for v in engine.embed(list(texts))]

    logger.info("Topic model %s loaded", model)
    return Topics(embed)
