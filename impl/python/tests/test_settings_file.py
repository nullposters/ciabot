import pytest

from ciabot.embeds import Rule
from ciabot.matching import Term
from ciabot.reactions import ReactionRule
from ciabot.settings_file import MAX_FILE_SIZE, FileError, dump, load, read
from ciabot.store import FEATURES, Exclusion, GuildSettings, Tally, ValidationError, default_tallies

U = 284876500480557056


def custom() -> tuple[GuildSettings, list[Tally]]:
    s = GuildSettings(
        1,
        enabled=False,
        base_chance=0.3,
        random_chance=0.005,
        random_word_chance=0.12,
        random_mode="keywords",
        triggers=[Term("nuke"), Term("black site"), Term("glow", "substring")],
        styles=["[REDACTED]", 'say "hi" \\ ███'],
        bypass_prefix="",
        channel_mode="deny",
        channels={10, 20},
        channels_cover="everything",
        tallies_enabled=False,
        embeds_mode="reply",
        tracking_sticker=77,
        tracking_sticker_chance=25,
        tracking_sticker_cooldown=3600,
        embed_fixes=[Rule("x.com", "fxtwitter.com"), Rule("example.com", "fix.example.org", keep_query=True)],
        reactions=[ReactionRule(U, "🇱🇮🇧", 20)],
        reactions_enabled=False,
        exclusions=[Exclusion("user", U, frozenset({"tallies"})), Exclusion("role", 9, frozenset(FEATURES))],
    )
    tallies = [
        *default_tallies(1),
        Tally(1, "pets", [], "🐾", header="Pet people", cooldown_s=60, topic=["cat", "dog"], topic_threshold=40),
    ]
    return s, tallies


def roundtrip(text, settings=None, tallies=None):
    return load(read(text.encode()), settings or GuildSettings(1), tallies or [])


def test_everything_round_trips():
    s, tallies = custom()
    loaded = roundtrip(dump(s, tallies), GuildSettings(1), [])
    assert loaded.settings == s and loaded.tallies == tallies and loaded.ignored == []
    default = GuildSettings(1)
    assert roundtrip(dump(default, [])).settings == default


def test_the_file_uses_the_spec_names_and_units():
    s, tallies = custom()
    text = dump(s, tallies, "CIABot settings for Test\nline two")
    assert text.startswith("# CIABot settings for Test\n# line two\n\nformat = 1\n")
    for line in (
        "base_chance = 30",
        "random_chance = 50",
        "random_word_chance = 1200",
        'random_mode = "keywords"',
        "tracking_sticker = 77",
        "tracking_sticker_cooldown = 3600",
        "channels = [\n    10,\n    20,\n]",
        'name = "pets"',
        "cooldown = 60",
        "skip_urls = true",
        '[[exclusions]]\nuser = 284876500480557056\nfeatures = [\n    "tallies",\n]',
    ):
        assert line in text
    # The experimental Python-only keys are left out at their defaults.
    plain = dump(GuildSettings(1), default_tallies(1))
    assert "random_mode" not in plain and "topic" not in plain
    assert "tracking_sticker = 0" in plain


def test_keys_left_out_keep_their_values():
    s, tallies = custom()
    loaded = roundtrip('format = 1\n[words]\nword = ["  dirty   bomb "]\n', s, tallies)
    assert loaded.settings.triggers == [Term("dirty bomb")]
    assert loaded.tallies is None
    assert loaded.settings.styles == s.styles and loaded.settings.tracking_sticker == 77
    assert roundtrip("format = 1\ntallies = []\n", s, tallies).tallies == []
    # A tally in the file is complete: its left-out keys get their defaults.
    loaded = roundtrip('format = 1\n[[tallies]]\nname = " JS "\nreaction = "bad"\nwords = {substring = ["js"]}\n')
    assert loaded.tallies == [Tally(1, "js", [Term("js", "substring")], "🇧🇦🇩")]


def test_unknown_keys_are_ignored_and_reported():
    text = """format = 1
colour = "blue"
embed_fixes = [{ site = "instagram.com", host = "kkinstagram.com", upload = true, mirror = 1 }]
[words]
word = ["nuke"]
regex = ["n.ke"]
[[tallies]]
name = "x"
reaction = "🎉"
words = { word = ["x"] }
emoji = "no"
"""
    loaded = roundtrip(text)
    assert loaded.ignored == ["colour", "embed_fixes[1].mirror", "words.regex", "tallies[1].emoji"]
    assert loaded.settings.embed_fixes == [Rule("instagram.com", "kkinstagram.com", upload=True)]


@pytest.mark.parametrize(
    "text, problem",
    [
        ("base_chance = 20.5", "`base_chance` must be a whole percent"),
        ("enabled = 1", "`enabled` must be true or false"),
        ('channels = ["123"]', "`channels` must be a list of channel IDs"),
        ("channels = [5, 5]\nchannel_mode = 'deny'", "`channels` lists a channel twice"),
        ("words = { word = [1] }", "`words.word` must be a list of text"),
        ("words = { word = ['  '] }", "`words.word` has a blank word"),
        ("embeds_mode = 'upload'", "`embeds_mode` must be one of reply, replace"),
        ("channels = [5]", "`channels` must be empty when `channel_mode` is all"),
        ("embed_fixes = [{ site = 'x.com' }]", "`embed_fixes[1]` needs `host`"),
        ("embed_fixes = [{ site = 'x.com', host = 'm.x.com' }]", "m.x.com is part of x.com itself"),
        ("reactions = [{ user = 'me', reaction = 'x' }]", "`reactions[1].user` must be a user ID"),
        ("tallies = [{ reaction = 'x' }]", "`tallies[1]` needs `name`"),
        ("tallies = [{ name = 'a b', reaction = 'x', words = { word = ['a'] } }]", "tally names are 1 to 32"),
        ("tallies = [{ name = 'a', reaction = 'x' }]", "tally a: a tally needs words or a topic"),
        ("base_chance = 95", "the max chance can't be lower than the base chance"),
        ("words = { word = ['Nuke'], substring = ['nuke'] }", "trigger words can't be listed twice"),
        ("tracking_sticker_chance = 0", "the sticker chance must be between 1% and 100%"),
    ],
)
def test_problems_are_reported(text, problem):
    with pytest.raises(FileError, match=problem.replace("(", r"\(").replace(".", r"\.").replace("[", r"\[")):
        roundtrip(f"format = 1\n{text}\n")


def test_every_problem_at_once():
    with pytest.raises(FileError) as e:
        roundtrip("format = 1\nenabled = 'yes'\nescalation = 'lots'\ntallies = 3\n")
    assert str(e.value).count("must be") == 3


def test_tally_list_rules():
    tally = "[[tallies]]\nname = 'a'\nreaction = 'x'\nwords = { word = ['a'] }\n"
    with pytest.raises(FileError, match="two tallies have the same name"):
        roundtrip("format = 1\n" + tally * 2)
    many = "".join(f"[[tallies]]\nname = 't{i}'\nreaction = 'x'\nwords = {{ word = ['a'] }}\n" for i in range(26))
    with pytest.raises(FileError, match="at most 25 tallies"):
        roundtrip("format = 1\n" + many)


def test_an_empty_channel_list_means_everywhere():
    s = roundtrip("format = 1\nchannel_mode = 'allow'\nchannels = []\n").settings
    assert (s.channel_mode, s.channels) == ("all", set())


@pytest.mark.parametrize(
    "data, problem",
    [
        (b"enabled = ", "it isn't valid TOML"),
        (b"enabled = true", "it needs `format = 1`"),
        (b"format = 2", "from a newer version of the bot"),
        (b"\xff\xfe", "isn't UTF-8"),
        (b"format = 1\n" + b"#" * MAX_FILE_SIZE, "over 256 KB"),
    ],
)
def test_unreadable_files(data, problem):
    with pytest.raises(FileError, match=problem):
        read(data)


def test_a_byte_order_mark_is_fine():
    assert read("﻿format = 1\n".encode()) == {"format": 1}


def test_store_import_keeps_counts_of_tallies_that_stay(store):
    store.ensure_guild(1)
    js = store.tally(1, "js")
    store.save_tally(Tally(1, "old", [Term("old")], "👴"), new=True)
    store.count(js, 5)
    store.count(store.tally(1, "old"), 5)
    changed = Tally(1, "js", [Term("js", "substring")], "🤮")
    new_settings = GuildSettings(1, base_chance=0.1)
    store.import_settings(new_settings, [changed, Tally(1, "new", [Term("new")], "🆕")])
    assert store.guild(1).base_chance == 0.1
    assert [t.name for t in store.tallies(1)] == ["js", "new"]
    assert store.tally(1, "js").reaction == "🤮" and store.leaderboard(1, "js") == [(5, 1)]
    assert store.leaderboard(1, "old") == []


def test_store_import_changes_nothing_on_a_problem(store):
    store.ensure_guild(1)
    with pytest.raises(ValidationError, match="two tallies have the same name"):
        store.import_settings(GuildSettings(1, base_chance=0.1), [Tally(1, "a", [Term("a")], "x")] * 2)
    assert store.guild(1).base_chance == 0.2 and [t.name for t in store.tallies(1)] == ["js"]
    store.import_settings(GuildSettings(1, base_chance=0.1), None)
    assert [t.name for t in store.tallies(1)] == ["js"]


def test_exclusions_in_files():
    loaded = roundtrip("format = 1\nexclusions = [{ role = 5 }, { user = 6, features = ['embeds', 'tallies'] }]\n")
    assert loaded.settings.exclusions == [
        Exclusion("role", 5, frozenset(FEATURES)),
        Exclusion("user", 6, frozenset({"embeds", "tallies"})),
    ]


@pytest.mark.parametrize(
    "text, problem",
    [
        ("exclusions = [{ features = ['tallies'] }]", "needs a `user` or a `role`, not both"),
        ("exclusions = [{ user = 1, role = 2 }]", "needs a `user` or a `role`, not both"),
        ("exclusions = [{ user = 1, features = ['dancing'] }]", "must be some of redaction"),
        ("exclusions = [{ user = 1, features = [] }]", "must be some of redaction"),
        ("exclusions = [{ user = '1' }]", "must be a user ID"),
        ("exclusions = [{ user = 1 }, { user = 1 }]", "excluded twice"),
    ],
)
def test_exclusion_problems_in_files(text, problem):
    with pytest.raises(FileError, match=problem.replace("`", ".")):
        roundtrip(f"format = 1\n{text}\n")
