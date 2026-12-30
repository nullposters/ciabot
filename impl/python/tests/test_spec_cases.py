"""Runs the shared cases in spec/cases (format: spec/cases/README.md) against this implementation.

A missing or unreadable case file fails the run; it is never skipped.
"""

import json
import random
from collections import Counter
from pathlib import Path
from types import SimpleNamespace

import discord
import pytest

from ciabot import data_file, expressions, raads
from ciabot.bot import CiaBot
from ciabot.commands import bulk_add, bulk_entries
from ciabot.dossiers import File, Totals, closest, interest_problems, interests, render
from ciabot.embeds import DEFAULT_RULES, Rule, fake_query, find_fixes, fix_text, has_tracking, parse_host, parse_site
from ciabot.matching import MODES, Term, find, has_link
from ciabot.reactions import ReactionRule, drawn
from ciabot.reactions import rule_problems as reaction_problems
from ciabot.redaction import DEFAULT_STYLES, Chances, redact, redact_triggers
from ciabot.replay import MAX_MESSAGE_LENGTH, ReplyTo, replay_text
from ciabot.settings_file import FileError, as_data, dump
from ciabot.settings_file import load as load_settings
from ciabot.settings_file import read as read_settings
from ciabot.store import DEFAULT_TOPIC_THRESHOLD, MAX_TERMS, Exclusion, GuildSettings, Store, Tally, default_tallies
from ciabot.sync import Sync, acting_bot
from ciabot.tallies import counted, parse_reaction
from ciabot.topics import STOPWORDS, candidates, plain_text, scorable

from .conftest import make_config

# The repository's spec/cases, found upward from here, so the tests also run from mutmut's copy of
# this folder (mutants/, see README: Mutation testing).
CASES = next(p / "spec" / "cases" for p in Path(__file__).resolve().parents if (p / "spec" / "cases").is_dir())


def load(name, sections=("cases",)):
    data = json.loads((CASES / name).read_text(encoding="utf-8"))
    assert data["version"] == 1, f"{name}: unsupported version {data['version']}"
    for section in sections:
        names = [c["name"] for c in data[section]]
        assert len(names) == len(set(names)), f"{name}: duplicate case names in {section}"
    return data


MATCH = load("match.json")
REDACT = load("redact.json")
URL = load("url.json")
REPLAY = load("replay.json")
TALLY = load("tally.json", ("counting", "reactions"))
EMBED = load("embed.json", ("cases", "sites", "hosts"))
EMBED_REPLACE = load("embed_replace.json", ("cases", "tracking"))
REACTIONS = load("reactions.json", ("cases", "invalid"))
FAKE_QUERY = load("fake_query.json")
RANDOM_REDACT = load("random_redact.json")
BULK_WORDS = load("bulk_words.json")
SETTINGS_FILE = load("settings_file.json")
DATA_FILE = load("data_file.json", sections=("imports", "invalid"))
EXCLUSIONS = load("exclusions.json", ("cases", "invalid", "valid"))
DOSSIERS = load("dossiers.json", ("files", "closest", "invalid_interests", "valid_interests", "settings_files"))
RAADS = load("raads.json", ("cases", "links", "data_files"))
SYNC = load("sync.json", ("cases", "acting"))
# Planned sections (spec/cases/README.md): this bot has built them.
EXPRESSIONS = load("planned/expressions.json", ("offers", "names", "custom_names", "links"))
TOPICS = load(
    "topics.json",
    ("plain_text", "candidates", "keyword_redact", "counting", "invalid_tallies", "valid_tallies", "settings_files"),
)


def terms(raw):
    out = []
    for t in raw:
        mode = t.get("mode", "word").strip().lower() or "word"
        assert mode in MODES, f"unknown mode {t.get('mode')!r}"
        # Built directly, not with Term.parse: the matcher must normalize terms itself.
        out.append(Term(t["text"], mode))
    return out


def chances(raw):
    raw = raw or REDACT["default_chances"]
    assert set(raw) == {"base", "escalation", "max"}, f"chances need base, escalation and max: {raw}"
    return Chances(base=raw["base"], escalation=raw["escalation"], max=raw["max"])


class Draws:
    """A random source that hands out the case's draws, checking each against what was asked."""

    def __init__(self, draws):
        self.draws, self.used = list(draws), 0

    def randrange(self, stop):
        assert self.used < len(self.draws), f"asked for draw {self.used + 1}, only {len(self.draws)} given"
        value = self.draws[self.used]
        assert 0 <= value < stop, f"draw {self.used + 1} is {value}, out of range for [0, {stop})"
        self.used += 1
        return value

    def random(self):
        raise AssertionError("the spec allows only integer draws")


def test_defaults_match_the_spec():
    assert chances(None) == Chances()
    assert list(DEFAULT_STYLES) == REDACT["default_styles"]


@pytest.mark.parametrize("case", MATCH["cases"], ids=lambda c: c["name"])
def test_match(case):
    text = case["text"]
    assert [text[s:e] for s, e, _ in find(text, terms(case["terms"]))] == case["want"]


@pytest.mark.parametrize("case", URL["cases"], ids=lambda c: c["name"])
def test_url(case):
    assert has_link(case["text"]) is case["want"]


@pytest.mark.parametrize("case", REDACT["chances"], ids=lambda c: c["name"])
def test_chance(case):
    assert chances(case.get("chances")).for_trigger(case["n"]) == case["want"]


@pytest.mark.parametrize("case", REDACT["cases"], ids=lambda c: c["name"])
def test_redact(case):
    rng = Draws(case["draws"])
    styles = case.get("styles", REDACT["default_styles"])
    got = redact_triggers(case["text"], terms(case["triggers"]), chances(case.get("chances")), styles, rng)
    want = case["want"]
    assert (got.text, got.changed, got.found, got.redacted) == (
        want["text"],
        want["changed"],
        want["found"],
        want["redacted"],
    )
    assert rng.used == len(rng.draws), f"used {rng.used} of {len(rng.draws)} draws"


def random_chances(raw):
    raw = raw or RANDOM_REDACT["default_chances"]
    assert set(raw) == {"random", "random_word"}, f"chances need random and random_word: {raw}"
    return Chances(**{**vars(chances(None)), "random": raw["random"], "random_word": raw["random_word"]})


def test_random_defaults_match_the_spec():
    assert random_chances(None) == Chances()


@pytest.mark.parametrize("case", RANDOM_REDACT["cases"], ids=lambda c: c["name"])
def test_random_redact(case):
    rng = Draws(case["draws"])
    styles = case.get("styles", REDACT["default_styles"])
    triggers = terms(case.get("triggers", []))
    assert redact(case["text"], triggers, random_chances(case.get("chances")), styles, rng) == case["want"]
    assert rng.used == len(rng.draws), f"used {rng.used} of {len(rng.draws)} draws"


def test_replay_limit_matches_the_spec():
    assert REPLAY["max_length"] == MAX_MESSAGE_LENGTH


@pytest.mark.parametrize("case", REPLAY["cases"], ids=lambda c: c["name"])
def test_replay(case):
    assert ("censored" in case) != ("censored_repeat" in case), "need exactly one of censored, censored_repeat"
    if "censored" in case:
        censored = case["censored"]
    else:
        censored = case["censored_repeat"]["unit"] * case["censored_repeat"]["count"]
    reply = None
    if "reply" in case:
        r = case["reply"]
        author = r.get("author_id")
        reply = ReplyTo(int(r["guild_id"]), int(r["channel_id"]), int(r["message_id"]), int(author) if author else None)
    wants = [k for k in ("want", "want_length", "too_long") if k in case]
    assert len(wants) == 1, f"need exactly one of want, want_length, too_long; got {wants}"

    got = replay_text(censored, reply)
    if "want" in case:
        assert got == case["want"]
    elif "want_length" in case:
        assert got is not None and len(got) == case["want_length"]
    else:
        assert case["too_long"] is True and got is None


def tally(raw, guild_id=1):
    return Tally(
        guild_id,
        raw["name"],
        terms(raw["words"]),
        raw.get("reaction", "😀"),
        header=raw.get("header", ""),
        cooldown_s=raw.get("cooldown_s", 0),
        skip_links=raw.get("skip_urls", False),
    )


def test_default_tallies():
    want = [tally(raw) for raw in TALLY["default_tallies"]]
    assert default_tallies(1) == want


@pytest.mark.parametrize("case", TALLY["counting"], ids=lambda c: c["name"])
def test_tally_counting(case):
    got = counted(case["text"], [tally(raw) for raw in case["tallies"]])
    assert [t.name for t in got] == case["want"]


@pytest.mark.parametrize("case", TALLY["reactions"], ids=lambda c: c["name"])
def test_tally_reaction(case):
    assert ("want" in case) != ("invalid" in case), "need exactly one of want, invalid"
    if "want" in case:
        assert parse_reaction(case["reaction"]) == case["want"]
    else:
        assert case["invalid"] is True
        with pytest.raises(ValueError):
            parse_reaction(case["reaction"])


def rules(raw):
    return [Rule(r["site"], r["host"], r.get("keep_query", False), r.get("upload", False)) for r in raw]


def test_default_embed_rules():
    assert rules(EMBED["default_rules"]) == list(DEFAULT_RULES)


@pytest.mark.parametrize("case", EMBED["cases"], ids=lambda c: c["name"])
def test_embed_fixes(case):
    got = find_fixes(case["text"], rules(case.get("rules", EMBED["default_rules"])))
    assert got.links == case["want"]
    assert got.hide_previews is case["hide_previews"]
    if "upload" in case:
        assert [u.source for u in got.uploads] == case["upload"]


def read(parse, case):
    assert ("want" in case) != ("invalid" in case), "need exactly one of want, invalid"
    if "want" in case:
        assert parse() == case["want"]
    else:
        assert case["invalid"] is True
        with pytest.raises(ValueError):
            parse()


@pytest.mark.parametrize("case", EMBED["sites"], ids=lambda c: c["name"])
def test_embed_site(case):
    read(lambda: parse_site(case["value"]), case)


@pytest.mark.parametrize("case", EMBED["hosts"], ids=lambda c: c["name"])
def test_embed_host(case):
    read(lambda: parse_host(case["value"], case["site"]), case)


@pytest.mark.parametrize("case", EMBED_REPLACE["cases"], ids=lambda c: c["name"])
def test_embed_replace(case):
    rules = [Rule.from_json(r) for r in case.get("rules", EMBED["default_rules"])]
    assert fix_text(case["text"], rules) == case["want"]


@pytest.mark.parametrize("case", EMBED_REPLACE["tracking"], ids=lambda c: c["name"])
def test_embed_tracking(case):
    rules = [Rule.from_json(r) for r in case.get("rules", EMBED["default_rules"])]
    assert has_tracking(case["text"], rules) is case["want"]


KINDS = {"a": str.islower, "A": str.isupper, "0": str.isdigit}


@pytest.mark.parametrize("case", FAKE_QUERY["cases"], ids=lambda c: c["name"])
def test_fake_query(case):
    query, mask = case["query"], case["mask"]
    assert len(mask) == len(query), "the mask must match the query"
    for _ in range(20):  # different draws each time
        fake = fake_query(query, random.Random())
        assert len(fake) == len(query), fake
        for got, was, kind in zip(fake, query, mask, strict=True):
            if kind == "-":
                assert got == was, fake
            else:
                assert got.isascii() and KINDS[kind](got), fake


def reaction_rules(raw):
    return [ReactionRule.from_json(r) for r in raw]


@pytest.mark.parametrize("case", REACTIONS["cases"], ids=lambda c: c["name"])
def test_reactions(case):
    draws = list(case["draws"])

    def draw(n):
        assert n == 100, "reaction draws are IntN(100)"
        assert draws, "more draws than the case gives"
        return draws.pop(0)

    got = drawn(reaction_rules(case["rules"]), int(case["author"]), draw, case.get("tallies", []))
    assert got == case["want"]
    assert draws == [], "fewer draws than the case gives"


@pytest.mark.parametrize("case", REACTIONS["invalid"], ids=lambda c: c["name"])
def test_invalid_reaction_rules(case):
    assert reaction_problems(reaction_rules(case["rules"]))


def test_bulk_words_limit():
    assert BULK_WORDS["max_words"] == MAX_TERMS


@pytest.mark.parametrize("case", BULK_WORDS["cases"], ids=lambda c: c["name"])
def test_bulk_words(case):
    triggers = terms(case.get("words", [])) + [Term(f"w{i}") for i in range(case.get("fill", 0))]
    result = bulk_add(triggers, bulk_entries(case["input"], case.get("match", "word")))
    want = case["want"]
    got = {
        "added": len(result.added),
        "already_listed": result.listed,
        "repeated": result.repeated,
        "too_long": result.too_long,
        "cut": result.cut,
        "last": result.added[-1].text if result.added else None,
    }
    assert got == {k: want[k] for k in got}
    if "words" in want:
        assert triggers == terms(want["words"])
    if "count" in want:
        assert len(triggers) == want["count"]


@pytest.mark.parametrize("case", SETTINGS_FILE["cases"] + TOPICS["settings_files"], ids=lambda c: c["name"])
def test_settings_file(case):
    assert ("want" in case) != ("invalid" in case), "need exactly one of want, invalid"
    tallies = default_tallies(1)

    def apply():
        return load_settings(read_settings(case["file"].encode()), GuildSettings(1))

    if "invalid" in case:
        assert case["invalid"] is True
        with pytest.raises(FileError):
            apply()
        return
    loaded, want = apply(), case["want"]
    got = as_data(loaded.settings, tallies if loaded.tallies is None else loaded.tallies)
    assert {k: got[k] for k in want.get("settings", {})} == want.get("settings", {})
    if "tallies" in want:
        assert got["tallies"] == want["tallies"]
    assert sorted(loaded.ignored) == want["ignored"]


def exclusion_settings(raw):
    s = GuildSettings(1, exclusions=[Exclusion.from_json(e) for e in raw])
    s.validate()
    return s


@pytest.mark.parametrize("case", EXCLUSIONS["cases"], ids=lambda c: c["name"])
def test_exclusions(case):
    s = exclusion_settings(case["exclusions"])
    assert sorted(s.excluded_from(int(case["author"]), [int(r) for r in case["roles"]])) == case["want"]


@pytest.mark.parametrize("case", EXCLUSIONS["invalid"], ids=lambda c: c["name"])
def test_invalid_exclusions(case):
    with pytest.raises(ValueError):
        exclusion_settings(case["exclusions"])


@pytest.mark.parametrize("case", EXCLUSIONS["valid"], ids=lambda c: c["name"])
def test_valid_exclusions(case):
    exclusion_settings(case["exclusions"])


def test_every_case_file_is_run():
    # A new file in spec/cases must get a runner here: the spec says to run every case.
    assert {p.name for p in CASES.glob("*.json")} == {
        "match.json",
        "redact.json",
        "url.json",
        "replay.json",
        "tally.json",
        "embed.json",
        "embed_replace.json",
        "fake_query.json",
        "random_redact.json",
        "reactions.json",
        "bulk_words.json",
        "settings_file.json",
        "exclusions.json",
        "dossiers.json",
        "data_file.json",
        "topics.json",
        "raads.json",
        "sync.json",
    }
    assert {p.name for p in (CASES / "planned").glob("*.json")} == {"expressions.json"}


@pytest.mark.parametrize("case", RAADS["cases"], ids=lambda c: c["name"])
def test_raads(case, tmp_path):
    store = Store(tmp_path / "ciabot.db")
    try:
        for i, step in enumerate(case["steps"]):
            # A missing score is passed as None, the way the handler gets one Discord didn't send.
            server, user = int(step["server"]), int(step["user"])
            got = raads.run(store, server, user, step["command"], step.get("score"), link=case.get("link", ""))
            assert got == step["want"], f"step {i}"
            # Every reply goes through reply(), which sends it ephemerally (test_raads checks that).
            assert step["ephemeral"] is True, f"step {i}"
    finally:
        store.close()


@pytest.mark.parametrize("case", RAADS["data_files"], ids=lambda c: c["name"])
def test_raads_data_files(case, tmp_path):
    store = Store(tmp_path / "ciabot.db")
    try:
        store.ensure_guild(1)
        for user, score in case.get("before", {}).items():
            store.set_raads(1, int(user), score)
        text = json.dumps(case["file"]).encode()
        if case.get("invalid"):
            with pytest.raises(data_file.DataError):
                data_file.load(text, today=DATA_NOW // DAY)
            assert {str(u): s for u, s in store.raads_board(1)} == case.get("before", {})
            return
        data = data_file.load(text, today=DATA_NOW // DAY)
        assert sorted(data.ignored) == sorted(case.get("ignored", []))
        data_file.apply(store, 1, data)
        assert {str(u): s for u, s in store.raads_board(1)} == case["want"]
        exported = json.loads(data_file.dump(store, 1, now=DATA_NOW))["raads"]
        assert {e["user"]: e["score"] for e in exported} == case["want"]
        assert len(exported) == len(case["want"])
    finally:
        store.close()


@pytest.mark.parametrize("case", RAADS["links"], ids=lambda c: c["name"])
def test_raads_links(case):
    if case.get("invalid"):
        with pytest.raises(ValueError):
            raads.read_link(case["value"])
    else:
        assert raads.read_link(case["value"]) == case["want"]


def dossier_totals(raw):
    hours = [0] * 24
    for hour, n in raw.get("hours", {}).items():
        hours[int(hour)] = n
    return Totals(
        messages=raw.get("messages", 0),
        scored=raw.get("scored", 0),
        redactions=raw.get("redactions", 0),
        hours=hours,
        interests=Counter(raw.get("interests", {})),
        channels=Counter({int(k): v for k, v in raw.get("channels", {}).items()}),
        replies=Counter({int(k): v for k, v in raw.get("replies", {}).items()}),
    )


@pytest.mark.parametrize("case", DOSSIERS["files"], ids=lambda c: c["name"])
def test_dossier_files(case):
    top_tally = case.get("top_tally")
    f = File(
        name=case["display_name"],
        user_id=int(case["agent"]),
        days_enlisted=case["days_enlisted"],
        totals=dossier_totals(case["totals"]),
        known_interests=list(interests(case.get("interests", []))),
        topics_missing=case.get("topic_model"),
        top_tally=(top_tally[0], top_tally[1]) if top_tally else None,
    )
    assert render(f) == case["want"]


@pytest.mark.parametrize("case", DOSSIERS["closest"], ids=lambda c: c["name"])
def test_dossier_closest_interest(case):
    assert closest(case["interests"], case["scores"]) == case["want"]


@pytest.mark.parametrize("case", DOSSIERS["invalid_interests"], ids=lambda c: c["name"])
def test_invalid_dossier_interests(case):
    assert interest_problems(case["interests"])


@pytest.mark.parametrize("case", DOSSIERS["valid_interests"], ids=lambda c: c["name"])
def test_valid_dossier_interests(case):
    assert not interest_problems(case["interests"])


DOSSIER_KEYS = ("dossier_interests", "dossier_examples", "dossier_reactions", "dossier_channels")


@pytest.mark.parametrize("case", DOSSIERS["settings_files"], ids=lambda c: c["name"])
def test_dossier_settings_files(case):
    settings = GuildSettings(1)
    if "before" in case:
        settings = load_settings(read_settings(case["before"].encode()), settings).settings
        settings.validate()
    if case.get("invalid"):
        with pytest.raises(FileError):
            load_settings(read_settings(case["file"].encode()), settings)
        return
    loaded = load_settings(read_settings(case["file"].encode()), settings)
    loaded.settings.validate()
    exported = read_settings(dump(loaded.settings, []).encode())
    assert {k: exported.get(k, []) for k in DOSSIER_KEYS} == case["want"]
    assert sorted(loaded.left_out) == sorted(case.get("left_out", []))
    s = loaded.settings
    found = interests(s.dossier_interests, s.dossier_examples)
    for name, examples in case.get("examples_of", {}).items():
        assert found[name] == tuple(examples)


def test_built_in_interests():
    want = [(i["interest"], tuple(i["examples"])) for i in DOSSIERS["built_in_interests"]]
    assert list(interests().items()) == want


DAY = 86400
DATA_NOW = 1765000000


def data_server(before, now):
    store = Store(":memory:")
    store.ensure_guild(1)
    for t in list(store.tallies(1)):
        store.delete_tally(1, t.name)
    for name in before.get("tallies", {}):
        store.save_tally(Tally(1, name, [Term(name)], "👀"), new=True)
    raw = {"ciabot_data": 1, "pause": before.get("pause")}
    raw["tallies"] = [{"name": k, "counts": v} for k, v in before.get("tallies", {}).items()]
    if "dossiers" in before:
        raw["dossiers"] = before["dossiers"]
    data_file.apply(store, 1, data_file.load(json.dumps(raw).encode(), today=now // DAY))
    return store


def by(rows, key):
    return sorted(rows, key=lambda r: r[key])


def full_day(raw):
    totals = {"messages": 0, "scored": 0, "redactions": 0, "hours": [0] * 24}
    totals |= {"interests": {}, "channels": {}, "replies": {}}
    return {"day": raw["day"], "totals": totals | raw["totals"]}


def dossier_rows(rows):
    return [dict(d, days=by([full_day(day) for day in d["days"]], "day")) for d in by(rows, "user")]


@pytest.mark.parametrize("case", DATA_FILE["imports"], ids=lambda c: c["name"])
def test_data_file_import(case):
    now, want = case["now"], case["want"]
    store = data_server(case["before"], now)
    data = data_file.load(json.dumps(case["file"]).encode(), today=now // DAY)
    data_file.apply(store, 1, data)
    got = json.loads(data_file.dump(store, 1, now=now))
    assert got["pause"] == want["pause"]
    assert {t["name"]: by(t["counts"], "user") for t in got["tallies"]} == {
        name: by(counts, "user") for name, counts in want["tallies"].items()
    }
    assert dossier_rows(got["dossiers"]) == dossier_rows(want["dossiers"])
    assert sorted(n for n in data.counts if store.tally(1, n) is None) == want["skipped"]
    assert sorted(data.ignored) == sorted(want["ignored"])


@pytest.mark.parametrize("case", DATA_FILE["invalid"], ids=lambda c: c["name"])
def test_invalid_data_file(case):
    text = case["text"] if "text" in case else json.dumps(case["file"])
    with pytest.raises(data_file.DataError):
        data_file.load(text.encode(), today=DATA_NOW // DAY)


# Topics (spec 11).


def test_stopwords_match_the_spec():
    assert set(TOPICS["stopwords"]) == STOPWORDS and len(TOPICS["stopwords"]) == len(STOPWORDS)


def test_default_topic_threshold():
    assert TOPICS["default_threshold"] == DEFAULT_TOPIC_THRESHOLD


@pytest.mark.parametrize("case", TOPICS["plain_text"], ids=lambda c: c["name"])
def test_plain_text(case):
    assert plain_text(case["text"]) == case["want"]
    assert scorable(case["text"]) is case["scored"]


@pytest.mark.parametrize("case", TOPICS["candidates"], ids=lambda c: c["name"])
def test_candidates(case):
    text = case["text"]
    got = [{"key": key, "spans": [text[a:b] for a, b in spans]} for key, spans in candidates(text).items()]
    assert got == case["want"]


def ranked_keywords(ranking):
    """A stand-in for the model's ranking: the case's order of the candidates' keys."""

    def keywords(text):
        found = candidates(text)
        assert sorted(ranking) == sorted(found), f"ranking {ranking} isn't the candidates {list(found)}"
        return [found[key] for key in ranking]

    return keywords


@pytest.mark.parametrize("case", TOPICS["keyword_redact"], ids=lambda c: c["name"])
def test_keyword_redact(case):
    rng = Draws(case["draws"])
    styles = case.get("styles", REDACT["default_styles"])
    triggers = terms(case.get("triggers", []))
    ranking = case["ranking"]
    keywords = ranked_keywords(ranking) if ranking is not None else None
    got = redact(case["text"], triggers, random_chances(case.get("chances")), styles, rng, keywords)
    assert got == case["want"]
    assert rng.used == len(rng.draws), f"used {rng.used} of {len(rng.draws)} draws"


def topic_tally(raw):
    return Tally(
        1,
        raw["name"],
        terms(raw.get("words", [])),
        "😀",
        skip_links=raw.get("skip_urls", False),
        topic=raw.get("topic", []),
        topic_threshold=raw.get("threshold", DEFAULT_TOPIC_THRESHOLD),
    )


@pytest.mark.parametrize("case", TOPICS["counting"], ids=lambda c: c["name"])
def test_topic_counting(case):
    tallies = [topic_tally(raw) for raw in case["tallies"]]
    given = case["scores"]
    asked = []

    def scores(text, topics):
        # The model's scores, as the case gives them; like the model, too short a message isn't scored.
        if not scorable(text):
            return None
        names = [next(t.name for t in tallies if t.topic == topic) for topic in topics]
        asked.extend(names)
        return [given[name] for name in names]

    got = counted(case["text"], tallies, scores if given is not None else None)
    assert [t.name for t in got] == case["want"]
    if given is not None and scorable(case["text"]):
        assert sorted(asked) == sorted(given), "the model was asked about other tallies than the case scores"


@pytest.mark.parametrize("case", TOPICS["invalid_tallies"], ids=lambda c: c["name"])
def test_invalid_topic_tallies(case):
    with pytest.raises(ValueError):
        topic_tally(case["tally"]).validate()


@pytest.mark.parametrize("case", TOPICS["valid_tallies"], ids=lambda c: c["name"])
def test_valid_topic_tallies(case):
    topic_tally(case["tally"]).validate()


def no_send(text, body):
    raise AssertionError("applying sync messages sends nothing")


@pytest.mark.parametrize("case", SYNC["cases"], ids=lambda c: c["name"])
def test_sync(case):
    now, before, want = case["now"], case["before"], case["want"]
    store = data_server(before, now)
    for user, score in before.get("raads", {}).items():
        store.set_raads(1, int(user), score)
    for tally, message in before.get("counted", []):
        store.remember(1, "count", tally, int(message))
    for message in before.get("recorded", []):
        store.remember(1, "record", "", int(message))
    sync = Sync(store, 1, int(case["self"]), tuple(int(p) for p in case["peers"]), no_send)
    for m in case["messages"]:
        if not sync.accepts(int(m["author"])):
            continue
        text = m["text"] if "text" in m else json.dumps(m["file"], ensure_ascii=False)
        payload = sync.read(text.encode())
        if payload is not None:
            sync.apply(int(m["id"]), payload, now)
    got = json.loads(data_file.dump(store, 1, now=now))
    assert got["pause"] == want["pause"]
    assert {t["name"]: by(t["counts"], "user") for t in got["tallies"]} == {
        name: by(counts, "user") for name, counts in want["tallies"].items()
    }
    assert dossier_rows(got["dossiers"]) == dossier_rows(want["dossiers"])
    assert {r["user"]: r["score"] for r in got["raads"]} == want["raads"]
    settings = as_data(store.guild(1), store.tallies(1))
    for key, value in want.get("settings", {}).items():
        assert settings[key] == value, key
    assert not sync.pending


@pytest.mark.parametrize("case", SYNC["acting"], ids=lambda c: c["name"])
def test_sync_acting(case, tmp_path):
    me, peers = int(case["self"]), tuple(int(p) for p in case["peers"])
    config = make_config(tmp_path, sync_channel_id=4242, sync_peers=peers, sync_act=case["act"])
    bot = CiaBot(config, Store(":memory:"))
    bot._connection.user = discord.Object(id=me)
    bot.sync = Sync(bot.store, 1, me, peers, no_send)
    members = {int(user): SimpleNamespace(status=discord.Status(status)) for user, status in case["statuses"].items()}
    guild = SimpleNamespace(id=1, get_member=members.get)
    message = SimpleNamespace(id=int(case["message"]), guild=guild)
    want = None if case["want"] is None else int(case["want"])
    assert acting_bot(message.id, bot.candidates(guild)) == want
    assert bot.acts_on(message) == (want == me)


def case_reaction(raw):
    if isinstance(raw, str):
        return SimpleNamespace(emoji=raw)
    return SimpleNamespace(emoji=discord.PartialEmoji(name=raw["name"], id=int(raw["id"]), animated=raw["animated"]))


@pytest.mark.parametrize("case", EXPRESSIONS["offers"], ids=lambda c: c["name"])
def test_expression_offers(case):
    message = SimpleNamespace(
        content=case["text"],
        reactions=[case_reaction(r) for r in case["reactions"]],
        stickers=[SimpleNamespace(id=int(s["id"]), name=s["name"]) for s in case["stickers"]],
    )
    guild = SimpleNamespace(
        emojis=[SimpleNamespace(id=int(i)) for i in case["server_emojis"]],
        stickers=[SimpleNamespace(id=int(i)) for i in case["server_stickers"]],
    )
    got = expressions.message_offer(message, guild)
    want = [expressions.Item(w["kind"], int(w["id"]), w["name"], w.get("animated", False)) for w in case["want"]]
    assert (got.items, got.already, got.more) == (want, case["already"], case["more"])


@pytest.mark.parametrize("case", EXPRESSIONS["names"], ids=lambda c: c["name"])
def test_expression_names(case):
    items = [expressions.Item(case["kind"], n + 1, name) for n, name in enumerate(case["wanted"])]
    taken = [SimpleNamespace(name=n) for n in case["taken"]]
    guild = SimpleNamespace(
        emojis=taken if case["kind"] == "emoji" else [], stickers=taken if case["kind"] == "sticker" else []
    )
    assert expressions.names_for(items, guild) == case["want"]


@pytest.mark.parametrize("case", EXPRESSIONS["custom_names"], ids=lambda c: c["name"])
def test_expression_custom_names(case):
    assert expressions.typed_name(case["kind"], case["typed"]) == case["want"]


@pytest.mark.parametrize("case", EXPRESSIONS["links"], ids=lambda c: c["name"])
def test_message_links(case):
    want = case["want"] and (int(case["want"]["server"]), int(case["want"]["channel"]), int(case["want"]["message"]))
    assert expressions.read_link(case["link"]) == want
