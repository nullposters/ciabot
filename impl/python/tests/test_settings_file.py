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
    # The planned topic keys are left out at their defaults (spec 2.3).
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


TALLY = "name = 'a', reaction = 'x'"
BUILT_IN_EXAMPLES = "`dossier_examples`: `gaming` is built in, and only this server's own interests have examples"
SOME_OF = "must be some of redaction, tallies, embeds, reactions, dossiers"


@pytest.mark.parametrize(
    "text, problem",
    [
        ("base_chance = 20.5", "`base_chance` must be a whole percent"),
        ("random_chance = 1.5", "`random_chance` must be a whole number of hundredths of a percent"),
        ("enabled = 1", "`enabled` must be true or false"),
        ("tracking_sticker_chance = 'x'", "`tracking_sticker_chance` must be a whole number"),
        ("tracking_sticker = 'x'", "`tracking_sticker` must be a sticker ID, or 0 for none"),
        ("bypass_prefix = 1", "`bypass_prefix` must be text"),
        ("dossier_model = 1", "`dossier_model` must be an OpenRouter model ID, or empty for the template"),
        ("random_mode = 1", "`random_mode` must be one of words, keywords"),
        ("random_mode = 'all'", "`random_mode` must be one of words, keywords"),
        ("channel_mode = 'none'", "`channel_mode` must be one of all, allow, deny"),
        ("channels_cover = 'x'", "`channels_cover` must be one of redaction, everything"),
        ("embeds_mode = 'upload'", "`embeds_mode` must be one of reply, replace"),
        ("styles = 'x'", "`styles` must be a list of text"),
        ("styles = [1]", "`styles` must be a list of text"),
        ("dossier_interests = 'x'", "`dossier_interests` must be a list of text"),
        ("channels = 5", "`channels` must be a list of channel IDs"),
        ('channels = ["123"]', "`channels` must be a list of channel IDs"),
        ("channels = [5, 5]\nchannel_mode = 'deny'", "`channels` lists a channel twice"),
        ("channels = [5]", "`channels` must be empty when `channel_mode` is all"),
        ("dossier_channels = 5", "`dossier_channels` must be a list of channel IDs"),
        ("words = 5", "`words` must be a table with `word` and `substring` lists"),
        ("words = { word = [1] }", "`words.word` must be a list of text"),
        ("words = { word = ['  '] }", "`words.word` has a blank word"),
        ("embed_fixes = [{ site = 'x.com' }]", "`embed_fixes[1]` needs `host`"),
        ("embed_fixes = [{ site = 1, host = 'fx.com' }]", "`embed_fixes[1].site` must be a domain"),
        ("embed_fixes = [{ site = 'x.com', host = 1 }]", "`embed_fixes[1].host` must be a domain"),
        (
            "embed_fixes = [{ site = 'x.com', host = 'fx.com', keep_query = 1 }]",
            "`embed_fixes[1].keep_query` must be true or false",
        ),
        (
            "embed_fixes = [{ site = 'x.com', host = 'fx.com', upload = 1 }]",
            "`embed_fixes[1].upload` must be true or false",
        ),
        (
            "embed_fixes = [{ site = 'x.com', host = 'fx.com' }, { site = 'x.com', host = 'm.x.com' }]",
            "`embed_fixes[2]`: m.x.com is part of x.com itself, not a fixer",
        ),
        ("reactions = 5", "`reactions` must be a list of tables"),
        ("reactions = [5]", "`reactions` must be a list of tables"),
        ("reactions = [{ user = 'me', reaction = 'x' }]", "`reactions[1].user` must be a user ID"),
        ("reactions = [{ user = 1, reaction = 1 }]", "`reactions[1].reaction` must be text"),
        ("reactions = [{ user = 1, reaction = '🎉', chance = 'x' }]", "`reactions[1].chance` must be a whole percent"),
        ("dossier_examples = 5", "`dossier_examples` must be a list of tables"),
        ("dossier_examples = [{ interest = 1, examples = [] }]", "`dossier_examples[1].interest` must be text"),
        (
            "dossier_examples = [{ interest = 'birds', examples = 'x' }]",
            "`dossier_examples[1].examples` must be a list of text",
        ),
        (
            "dossier_interests = ['birds', 'cats']\n"
            "dossier_examples = [{ interest = 'birds', examples = ['owl'] }, { interest = 'cats', examples = [1] }]",
            "`dossier_examples[2].examples` must be a list of text",
        ),
        ("dossier_reactions = 5", "`dossier_reactions` must be a list of tables"),
        ("dossier_reactions = [{ interest = 1, reaction = 'x' }]", "`dossier_reactions[1].interest` must be text"),
        ("dossier_reactions = [{ interest = 'gaming', reaction = 1 }]", "`dossier_reactions[1].reaction` must be text"),
        # An entry for an interest the server won't have is left out, and the rest are still read.
        (
            "dossier_examples = [{ interest = 'nope', examples = ['a'] }, { interest = 'gaming', examples = ['b'] }]",
            BUILT_IN_EXAMPLES,
        ),
        (
            "dossier_interests = ['birds']\ndossier_examples = [{ interest = 'birds', examples = ['a'] }, "
            "{ interest = 'Birds', examples = ['b'] }, { interest = 'gaming', examples = ['c'] }]",
            f"`dossier_examples` lists `birds` twice; {BUILT_IN_EXAMPLES}",
        ),
        ("tallies = [{ reaction = 'x' }]", "`tallies[1]` needs `name`"),
        ("tallies = [{ name = 1, reaction = 'x' }]", "`tallies[1].name` must be text"),
        ("tallies = [{ name = 'a', reaction = 1 }]", "`tallies[1].reaction` must be text"),
        (f"tallies = [{{ {TALLY}, header = 1 }}]", "`tallies[1].header` must be text"),
        (f"tallies = [{{ {TALLY}, cooldown = 1.5 }}]", "`tallies[1].cooldown` must be whole seconds"),
        (f"tallies = [{{ {TALLY}, skip_urls = 1 }}]", "`tallies[1].skip_urls` must be true or false"),
        (
            f"tallies = [{{ {TALLY}, words = 1 }}]",
            "`tallies[1].words` must be a table with `word` and `substring` lists",
        ),
        (f"tallies = [{{ {TALLY}, words = {{ word = [1] }} }}]", "`tallies[1].words.word` must be a list of text"),
        (f"tallies = [{{ {TALLY}, topic = 'x' }}]", "`tallies[1].topic` must be a list of text"),
        (f"tallies = [{{ {TALLY}, topic = [1] }}]", "`tallies[1].topic` must be a list of text"),
        (f"tallies = [{{ {TALLY}, topic_threshold = 0.5 }}]", "`tallies[1].topic_threshold` must be a whole percent"),
        (
            f"tallies = [{{ {TALLY}, words = {{ word = ['a'] }} }}, "
            "{ name = 'a b', reaction = 'x', words = { word = ['b'] } }]",
            "`tallies[2].name`: tally names are 1 to 32 letters, digits, - or _",
        ),
        (f"tallies = [{{ {TALLY} }}]", "tally a: a tally needs words or a topic"),
        (
            f"tallies = [{{ {TALLY}, words = {{ word = [1] }} }}, {{ name = 'b', reaction = 'x' }}]",
            "`tallies[1].words.word` must be a list of text; tally b: a tally needs words or a topic",
        ),
        (
            f"tallies = [{{ {TALLY}, words = {{ word = ['a'] }} }}, "
            "{ name = 'A', reaction = 'x', words = { word = ['a'] } }]",
            "two tallies have the same name",
        ),
        ("exclusions = 5", "`exclusions` must be a list of tables"),
        ("exclusions = [{ role = 'x' }]", "`exclusions[1].role` must be a role ID"),
        ("exclusions = [{ user = '1' }]", "`exclusions[1].user` must be a user ID"),
        ("exclusions = [{ user = 1, features = 'x' }]", "`exclusions[1].features` must be a list of features"),
        ("exclusions = [{ features = ['tallies'] }]", "`exclusions[1]` needs a `user` or a `role`, not both"),
        ("exclusions = [{ user = 1 }, { user = 1, role = 2 }]", "`exclusions[2]` needs a `user` or a `role`, not both"),
        ("exclusions = [{ user = 1, features = ['dancing'] }]", f"`exclusions[1].features` {SOME_OF}"),
        (
            "exclusions = [{ user = 1, role = 2 }, { user = 3, features = ['dancing'] }]",
            f"`exclusions[1]` needs a `user` or a `role`, not both; `exclusions[2].features` {SOME_OF}",
        ),
        (
            "exclusions = [{ user = 1, features = [] }, { role = 2, features = ['dancing'] }]",
            f"`exclusions[1].features` {SOME_OF}; `exclusions[2].features` {SOME_OF}",
        ),
        ("exclusions = [{ user = 1 }, { user = 1 }]", "a user or role is excluded twice"),
        # Every problem is reported at once.
        (
            "enabled = 'yes'\nescalation = 'lots'\ntallies = 3",
            "`enabled` must be true or false; `escalation` must be a whole percent; `tallies` must be a list of tables",
        ),
        # Then the settings rules.
        ("base_chance = 95", "the max chance can't be lower than the base chance"),
        ("words = { word = ['Nuke'], substring = ['nuke'] }", "trigger words can't be listed twice (ignoring case)"),
        ("tracking_sticker_chance = 0", "the sticker chance must be between 1% and 100%"),
    ],
)
def test_problems_are_reported(text, problem):
    with pytest.raises(FileError) as e:
        roundtrip(f"format = 1\n{text}\n")
    assert str(e.value) == problem


def test_a_server_can_have_25_tallies():
    tallies = "".join(f"[[tallies]]\nname = 't{i}'\nreaction = 'x'\nwords = {{ word = ['a'] }}\n" for i in range(26))
    assert len(roundtrip("format = 1\n" + tallies[: tallies.index("[[tallies]]\nname = 't25'")]).tallies) == 25
    with pytest.raises(FileError) as e:
        roundtrip("format = 1\n" + tallies)
    assert str(e.value) == "a server can have at most 25 tallies"


def test_an_empty_channel_list_means_everywhere():
    s = roundtrip("format = 1\nchannel_mode = 'allow'\nchannels = []\n").settings
    assert (s.channel_mode, s.channels) == ("all", set())


@pytest.mark.parametrize(
    "data, problem",
    [
        (b"enabled = ", "it isn't valid TOML: Invalid value (at end of document)"),
        (b"enabled = true", "it isn't a settings file: it needs `format = 1` at the top"),
        (b"format = 2", "it's format 2, from a newer version of the bot; this one reads format 1"),
        (b"\xff\xfe", "the file isn't UTF-8 text"),
        (b"format = 1\n" + b"#" * MAX_FILE_SIZE, "the file is over 256 KB"),
    ],
)
def test_unreadable_files(data, problem):
    with pytest.raises(FileError) as e:
        read(data)
    assert str(e.value) == problem


def test_a_file_of_the_largest_size_is_read():
    data = b"format = 1\n"
    assert read(data + b"#" * (MAX_FILE_SIZE - len(data))) == {"format": 1}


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


def test_a_file_without_a_header_starts_with_the_format():
    assert dump(GuildSettings(1), []).startswith("format = 1\n")


def test_header_lines_become_comments_without_trailing_spaces():
    text = dump(GuildSettings(1), [], "  Title  \n\nend")
    assert text.startswith("#   Title\n#\n# end\n\nformat = 1\n")


def test_switching_the_channel_list_to_all_needs_it_empty():
    s = GuildSettings(1, channel_mode="deny", channels={10})
    with pytest.raises(FileError) as e:
        roundtrip("format = 1\nchannel_mode = 'all'\n", s)
    assert str(e.value) == "`channels` must be empty when `channel_mode` is all"
    # A file that leaves both out keeps the list as it is.
    assert roundtrip("format = 1\n", s).settings == s


def test_loading_leaves_the_current_settings_alone():
    s, tallies = custom()
    loaded = roundtrip("format = 1\nenabled = true\n", s, tallies).settings
    s.styles.append("changed later")
    s.embed_fixes.clear()
    assert loaded.styles == ["[REDACTED]", 'say "hi" \\ ███'] and len(loaded.embed_fixes) == 2


def test_unknown_word_modes_are_skipped():
    loaded = roundtrip("format = 1\nwords = { regex = ['n.ke'], word = ['nuke'] }\n")
    assert loaded.settings.triggers == [Term("nuke")]
    assert loaded.ignored == ["words.regex"]


def test_embed_fixes_left_out_keys_are_off():
    loaded = roundtrip("format = 1\nembed_fixes = [{ site = 'x.com', host = 'fxtwitter.com' }]\n")
    [rule] = loaded.settings.embed_fixes
    assert (rule.keep_query, rule.upload) == (False, False)


def test_dossier_entries_in_files():
    text = """format = 1
dossier_interests = ["birds"]
dossier_examples = [{ interest = "Birds", examples = ["owls", "crows"] }]
dossier_reactions = [{ interest = "GAMING", reaction = "🎮" }, { interest = "birds", reaction = "bad" }]
"""
    loaded = roundtrip(text)
    assert loaded.settings.dossier_examples == {"birds": ["owls", "crows"]}
    assert loaded.settings.dossier_reactions == {"gaming": "🎮", "birds": "🇧🇦🇩"}
    assert loaded.ignored == [] and loaded.left_out == []
