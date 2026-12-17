"""Data files: the pause, tally counts, RAADS-R scores and dossiers, for moving a server to another bot account."""

import json
from collections import Counter

import pytest

from ciabot import data_file
from ciabot.bot import CiaBot
from ciabot.dossiers import WINDOW_DAYS, Activity, Totals
from ciabot.store import FOREVER, Store, Tally

from .conftest import GUILD_ID, make_config
from .test_commands import attachment, command, guild_interaction, press, run_command

NOW = 1_765_000_000.0
TODAY = int(NOW // 86400)
A, B, C = 123456789012345678, 223456789012345678, 323456789012345678


@pytest.fixture
def tree(tmp_path, store):
    return CiaBot(make_config(tmp_path), store).tree


@pytest.fixture
def source(tmp_path):
    """The bot that exports: a paused server with counts and a dossier."""
    s = Store(tmp_path / "source.db")
    s.ensure_guild(GUILD_ID)
    s.update_guild(GUILD_ID, lambda g: setattr(g, "paused_until", NOW + 3600))
    js = s.tally(GUILD_ID, "js")
    s.count(js, A, now=NOW - 10)
    s.count(js, A, now=NOW - 5)
    s.count(js, B, now=NOW - 1.5)
    s.enlist(GUILD_ID, A, now=NOW - 30 * 86400)
    s.record(GUILD_ID, A, TODAY, Activity(3, 500, scored=True, interest="pets", replied_to=B))
    s.record(GUILD_ID, A, TODAY - 1, Activity(4, 501, redacted=True))
    s.set_raads(GUILD_ID, B, 90)
    yield s
    s.close()


@pytest.fixture
def target(tmp_path):
    s = Store(tmp_path / "target.db")
    s.ensure_guild(GUILD_ID)
    yield s
    s.close()


def export(store):
    return data_file.dump(store, GUILD_ID, now=NOW)


def move(source, target):
    data = data_file.load(export(source).encode(), today=TODAY)
    data_file.apply(target, GUILD_ID, data)
    return data


def test_dump_is_json_with_everything(source):
    raw = json.loads(export(source))
    assert [f["user"] for f in raw.pop("dossiers")] == [str(A)]  # test_dump_dossiers checks the rest
    assert raw == {
        "ciabot_data": 1,
        "pause": NOW + 3600,
        "tallies": [
            {
                "name": "js",
                "counts": [
                    {"user": str(A), "count": 2, "last": NOW - 5},
                    {"user": str(B), "count": 1, "last": NOW - 1.5},
                ],
            }
        ],
        "raads": [{"user": str(B), "score": 90}],
    }


def test_dump_pause_values(source):
    source.update_guild(GUILD_ID, lambda g: setattr(g, "paused_until", FOREVER))
    assert json.loads(export(source))["pause"] == "forever"
    source.update_guild(GUILD_ID, lambda g: setattr(g, "paused_until", NOW - 1))
    assert json.loads(export(source))["pause"] is None


def test_dump_dossiers(source):
    source.record(GUILD_ID, A, TODAY - WINDOW_DAYS, Activity(1, 500))  # already past the window
    source.enlist(GUILD_ID, C, now=NOW)
    files = json.loads(export(source))["dossiers"]
    assert [(f["user"], f["enlisted"], [d["day"] for d in f["days"]]) for f in files] == [
        (str(A), NOW - 30 * 86400, [TODAY - 1, TODAY]),
        (str(C), NOW, []),
    ]
    assert files[0]["days"][1]["totals"]["replies"] == {str(B): 1}


def test_moving_to_another_bot(source, target):
    target.count(target.tally(GUILD_ID, "js"), C, now=NOW)  # the new bot's own count goes
    source.enlist(GUILD_ID, C, now=NOW - 86400)  # enlisted, nothing recorded yet: still moves
    move(source, target)
    assert target.agents(GUILD_ID) == {A: NOW - 30 * 86400, C: NOW - 86400}
    assert target.guild(GUILD_ID).paused_until == NOW + 3600
    assert target.tally_counts(GUILD_ID, "js") == source.tally_counts(GUILD_ID, "js")
    assert target.leaderboard(GUILD_ID, "js") == [(A, 2), (B, 1)]
    assert target.dossier_files(GUILD_ID) == source.dossier_files(GUILD_ID)
    assert target.enlisted_at(GUILD_ID, A) == NOW - 30 * 86400


def test_import_without_dossiers_keeps_them(source, target):
    target.enlist(GUILD_ID, C, now=NOW)
    raw = json.loads(export(source))
    del raw["dossiers"]
    data = data_file.load(json.dumps(raw).encode(), today=TODAY)
    data_file.apply(target, GUILD_ID, data)
    assert data.files is None
    assert target.enlisted_at(GUILD_ID, C) == NOW and target.enlisted_at(GUILD_ID, A) is None


def test_dossiers_replace_only_the_people_in_the_file(source, target):
    target.enlist(GUILD_ID, A, now=NOW)
    target.record(GUILD_ID, A, TODAY, Activity(9, 509))
    target.enlist(GUILD_ID, C, now=NOW)
    move(source, target)
    assert target.dossier(GUILD_ID, A, TODAY).channels == Counter({500: 1, 501: 1})
    assert target.enlisted_at(GUILD_ID, C) == NOW


def test_tallies_left_out_or_missing(source, target):
    target.save_tally(Tally(GUILD_ID, "pets", [], "🐾", topic=["pets"]), new=True)
    target.count(target.tally(GUILD_ID, "pets"), C, now=NOW)
    source.save_tally(Tally(GUILD_ID, "food", [], "🍕", topic=["food"]), new=True)
    source.count(source.tally(GUILD_ID, "food"), A, now=NOW)
    data = data_file.load(export(source).encode(), today=TODAY)
    changes, notes = data_file.describe(target, GUILD_ID, data, NOW)
    assert "Skipped tally `food`: this server has none by that name. Import the settings file first." in notes
    data_file.apply(target, GUILD_ID, data)
    assert target.tally(GUILD_ID, "food") is None
    assert target.tally_counts(GUILD_ID, "pets") == [(C, 1, NOW)]


def test_describe(source, target):
    target.count(target.tally(GUILD_ID, "js"), C, now=NOW)
    data = data_file.load(export(source).encode(), today=TODAY)
    changes, notes = data_file.describe(target, GUILD_ID, data, NOW)
    assert changes == [
        f"Pause: none → until <t:{int(NOW + 3600)}:f>",
        "Tally `js`: counts for 2 people replace the counts for 1 person",
        "Dossiers: 1 file",
        "RAADS-R scores: 1 person",
    ]
    assert notes == ["Dossiers are off in this server: the files are kept, but not recorded or shown."]
    data_file.apply(target, GUILD_ID, data)
    assert data_file.describe(target, GUILD_ID, data, NOW) == ([], [])
    empty = data_file.load(
        b'{"ciabot_data": 1, "pause": "forever", "tallies": [{"name": "js", "counts": []}]}', today=TODAY
    )
    assert data_file.describe(target, GUILD_ID, empty, NOW)[0] == [
        f"Pause: until <t:{int(NOW + 3600)}:f> → until resumed",
        "Tally `js`: its counts for 2 people are cleared",
    ]


def test_a_file_without_pause_keeps_it(source, target):
    target.update_guild(GUILD_ID, lambda g: setattr(g, "paused_until", FOREVER))
    data = data_file.load(b'{"ciabot_data": 1}', today=TODAY)
    assert data.paused_until is None
    data_file.apply(target, GUILD_ID, data)
    assert target.guild(GUILD_ID).paused_until == FOREVER


def test_old_days_are_dropped_on_import(target):
    totals = Totals(messages=1, hours=[1] + [0] * 23, channels=Counter({500: 1}))
    raw = {
        "ciabot_data": 1,
        "dossiers": [
            {
                "user": str(A),
                "enlisted": NOW,
                "days": [{"day": TODAY - WINDOW_DAYS, "totals": totals.as_dict()}, {"day": TODAY, "totals": {}}],
            }
        ],
    }
    data = data_file.load(json.dumps(raw).encode(), today=TODAY)
    assert data.files is not None
    assert list(data.files[0][2]) == [TODAY]


@pytest.mark.parametrize(
    ("text", "problem"),
    [
        ("{", "isn't valid JSON"),
        ("[]", "isn't a data file"),
        ('{"format": 1}', "isn't a data file"),
        ('{"ciabot_data": 2}', "it's format 2"),
        ('{"ciabot_data": 1, "pause": "soon"}', '`pause` must be null, "forever", or a time'),
        ('{"ciabot_data": 1, "pause": -1}', "`pause` must be"),
        ('{"ciabot_data": 1, "tallies": {}}', "`tallies` must be a list"),
        ('{"ciabot_data": 1, "tallies": [{"name": "JS!", "counts": []}]}', "`tallies[0].name` must be a tally name"),
        ('{"ciabot_data": 1, "tallies": [{"name": "js"}]}', "`tallies[0]` needs `counts`"),
        (
            '{"ciabot_data": 1, "tallies": [{"name": "js", "counts": []}, {"name": "js", "counts": []}]}',
            "tally `js` is listed twice",
        ),
        (
            '{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": 5, "count": 1, "last": 0}]}]}',
            "`tallies[0].counts[0].user` must be a user ID, as text",
        ),
        (
            '{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": "5", "count": 0, "last": 0}]}]}',
            "`tallies[0].counts[0].count` must be a whole number, at least 1",
        ),
        (
            '{"ciabot_data": 1, "tallies": [{"name": "js", "counts": ['
            '{"user": "5", "count": 1, "last": 0}, {"user": "5", "count": 2, "last": 0}]}]}',
            "tally `js` counts user 5 twice",
        ),
        (
            '{"ciabot_data": 1, "dossiers": [{"user": "5", "enlisted": 0, "days": [{"day": 1, "totals": '
            '{"hours": [1]}}]}]}',
            "`dossiers[0].days[0].totals.hours` must be 24 whole numbers",
        ),
        (
            '{"ciabot_data": 1, "dossiers": [{"user": "5", "enlisted": 0, "days": [{"day": 1, "totals": '
            '{"channels": {"general": 1}}}]}]}',
            "`dossiers[0].days[0].totals.channels` must be keyed by IDs",
        ),
        (
            '{"ciabot_data": 1, "dossiers": [{"user": "5", "enlisted": 0, "days": []}, '
            '{"user": "5", "enlisted": 0, "days": []}]}',
            "user 5 has two dossiers",
        ),
    ],
)
def test_invalid_files(text, problem):
    with pytest.raises(data_file.DataError) as e:
        data_file.load(text.encode(), today=TODAY)
    assert problem in str(e.value)


def test_ignored_keys_and_problems_together():
    data = data_file.load(
        b'{"ciabot_data": 1, "colour": 1, "tallies": [{"name": "js", "counts": [], "emoji": "x"}]}', today=TODAY
    )
    assert data.ignored == ["colour", "tallies[0].emoji"]
    with pytest.raises(data_file.DataError) as e:
        data_file.load(b'{"ciabot_data": 1, "pause": "soon", "tallies": 3}', today=TODAY)
    assert str(e.value).count("must be") == 2


def test_is_data():
    assert data_file.is_data(b'\xef\xbb\xbf \n{"ciabot_data": 1}')
    assert not data_file.is_data(b"format = 1\n")
    assert not data_file.is_data(b"# comment\n{")


# Commands


def test_export_command(tree, store):
    store.ensure_guild(GUILD_ID)
    store.enlist(GUILD_ID, A)
    text, kwargs = run_command(tree, "cia-admin export", guild_interaction())
    assert len(kwargs["files"]) == 1
    text, kwargs = run_command(tree, "cia-admin export", guild_interaction(), True)
    assert [f.filename for f in kwargs["files"]] == ["cia-settings.toml", "cia-data.json"]
    assert "import the settings file there first, then the data file" in text
    assert "only give it to someone running the bot here" in text
    # Spec 2.5: dossiers are always in it, with no option to leave them out.
    assert json.loads(kwargs["files"][1].fp.read())["dossiers"][0]["user"] == str(A)
    assert [p.name for p in command(tree, "cia-admin export").parameters] == ["data"]


def test_import_data_command(tree, store):
    store.ensure_guild(GUILD_ID)
    store.count(store.tally(GUILD_ID, "js"), C)
    content = (
        '{"ciabot_data": 1, "pause": "forever", "x": 1, '
        '"tallies": [{"name": "js", "counts": [{"user": "5", "count": 3, "last": 1}]}]}'
    )
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(), attachment(content, "cia-data.json"))
    assert text.startswith("Importing **cia-data.json** would change:")
    assert "- Pause: none → until resumed" in text and "Ignored, as this bot doesn't know them: `x`." in text
    assert store.tally_counts(GUILD_ID, "js")[0][0] == C  # nothing saved yet
    done = press(kwargs["view"], "Import")
    assert done.startswith("Imported **cia-data.json**:\n- Pause: none → until resumed")
    assert store.tally_counts(GUILD_ID, "js") == [(5, 3, 1.0)]
    assert store.guild(GUILD_ID).paused_until == FOREVER
    same = run_command(tree, "cia-admin import", guild_interaction(), attachment(content, "cia-data.json"))[0]
    assert same.startswith("**cia-data.json** matches this server's data. Nothing to import.")
    bad = run_command(tree, "cia-admin import", guild_interaction(), attachment('{"ciabot_data": 1, "pause": 1'))[0]
    assert bad.startswith("ERROR: Not imported: it isn't valid JSON")


def test_dump_text(target):
    target.enlist(GUILD_ID, A, now=NOW)
    target.record(GUILD_ID, A, TODAY, Activity(3, 500, interest="café"))
    totals = (
        '{"messages": 1, "scored": 0, "redactions": 0, "hours": [0, 0, 0, 1' + ", 0" * 20 + "], "
        '"interests": {"café": 1}, "channels": {"500": 1}, "replies": {}}'
    )
    assert export(target) == (
        "{\n"
        '  "ciabot_data": 1,\n'
        '  "pause": null,\n'
        '  "tallies": [\n'
        '    {"name": "js", "counts": []}\n'
        "  ],\n"
        '  "raads": [],\n'
        '  "dossiers": [\n'
        f'    {{"user": "{A}", "enlisted": {NOW}, "days": [{{"day": {TODAY}, "totals": {totals}}}]}}\n'
        "  ]\n"
        "}\n"
    )


def test_dump_leaves_out_days_past_the_window(target):
    # Days the store hasn't pruned yet: recording a day only drops the ones before its own window.
    target.enlist(GUILD_ID, A, now=NOW)
    target.record(GUILD_ID, A, TODAY - WINDOW_DAYS, Activity(3, 500))
    target.record(GUILD_ID, A, TODAY - WINDOW_DAYS + 1, Activity(3, 500))
    [dossier] = json.loads(export(target))["dossiers"]
    assert [d["day"] for d in dossier["days"]] == [TODAY - WINDOW_DAYS + 1]


def problems(text: str | bytes) -> list[str]:
    with pytest.raises(data_file.DataError) as e:
        data_file.load(text if isinstance(text, bytes) else text.encode(), today=TODAY)
    return str(e.value).split("; ")


def file_with(key: str, value) -> str:
    return json.dumps({"ciabot_data": 1, key: value})


def tally(*counts, name="js"):
    return {"name": name, "counts": list(counts)}


def count(user="5", n=1, last=0):
    return {"user": user, "count": n, "last": last}


def dossier(*days, user="5", enlisted=0):
    return {"user": user, "enlisted": enlisted, "days": list(days)}


def day(totals, n=TODAY):
    return {"day": n, "totals": totals}


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        (b"\xff", ["the file isn't UTF-8 text"]),
        ('{"ciabot_data": 1, "pause": "soon"}', ['`pause` must be null, "forever", or a time in Unix seconds']),
        (
            file_with("tallies", [1, tally(name="JS!")]),
            ["`tallies[0]` must be an object", "`tallies[1].name` must be a tally name"],
        ),
        (
            file_with("tallies", [{}, 1]),
            ["`tallies[0]` needs `name`, `counts`", "`tallies[1]` must be an object"],
        ),
        (
            file_with("tallies", [tally(name="JS!"), tally(count(user="x"))]),
            ["`tallies[0].name` must be a tally name", "`tallies[1].counts[0].user` must be a user ID, as text"],
        ),
        (
            file_with("tallies", [tally(), tally(), tally(count(user="0"), name="pets")]),
            ["tally `js` is listed twice", "`tallies[2].counts[0].user` must be a user ID, as text"],
        ),
        (
            file_with("tallies", [tally(count(last=-1))]),
            ["`tallies[0].counts[0].last` must be a time, in Unix seconds"],
        ),
        # A user whose first count is wrong isn't counted twice by their second.
        (
            file_with("tallies", [tally(count(last=-1), count())]),
            ["`tallies[0].counts[0].last` must be a time, in Unix seconds"],
        ),
        (
            file_with("tallies", [tally(count(user="x"), count(user="y"))]),
            [
                "`tallies[0].counts[0].user` must be a user ID, as text",
                "`tallies[0].counts[1].user` must be a user ID, as text",
            ],
        ),
        (
            file_with("dossiers", [dossier(user="x"), dossier(user="y")]),
            ["`dossiers[0].user` must be a user ID, as text", "`dossiers[1].user` must be a user ID, as text"],
        ),
        (file_with("dossiers", [dossier(enlisted="x")]), ["`dossiers[0].enlisted` must be a time, in Unix seconds"]),
        (
            file_with("dossiers", [dossier(day({}, n=-1))]),
            ["`dossiers[0].days[0].day` must be a whole number, at least 0"],
        ),
        (file_with("dossiers", [dossier(day([]))]), ["`dossiers[0].days[0].totals` must be an object"]),
        (
            file_with("dossiers", [dossier(day({"scored": -1, "redactions": 1.5}))]),
            [
                "`dossiers[0].days[0].totals.scored` must be a whole number, at least 0",
                "`dossiers[0].days[0].totals.redactions` must be a whole number, at least 0",
            ],
        ),
        (
            file_with("dossiers", [dossier(day({"hours": [1.5] + [0] * 23}))]),
            ["`dossiers[0].days[0].totals.hours` must be 24 whole numbers"],
        ),
        (
            file_with("dossiers", [dossier(day({"interests": {"pets": 0}, "channels": {"0": 1}}))]),
            [
                "`dossiers[0].days[0].totals.interests` must be an object of whole numbers, at least 1",
                "`dossiers[0].days[0].totals.channels` must be keyed by IDs",
            ],
        ),
        (file_with("raads", [{"user": "x", "score": 1}]), ["`raads[0].user` must be a user ID, as text"]),
        (file_with("raads", [{"user": "5", "score": 241}]), ["`raads[0].score` must be a whole number from 0 to 240"]),
    ],
)
def test_problems_are_listed_exactly(text, expected):
    assert problems(text) == expected


def test_size_limit():
    def padded(size):
        start = b'{"ciabot_data": 1, "x": "'
        return start + b"a" * (size - len(start) - 2) + b'"}'

    limit = 8 * 1024 * 1024
    assert data_file.load(padded(limit), today=TODAY).ignored == ["x"]
    assert problems(padded(limit + 1)) == ["the file is over 8 MB"]


def test_smallest_ids_and_null_pause():
    raw = {
        "ciabot_data": 1,
        "pause": None,
        "tallies": [tally(count(user="1"))],
        "dossiers": [dossier(day({"channels": {"1": 1}, "replies": {"1": 2}}), user="1")],
    }
    data = data_file.load(json.dumps(raw).encode(), today=TODAY)
    assert data.paused_until == 0
    assert data.counts == {"js": [(1, 1, 0.0)]}
    assert data.files is not None
    [(user, _, days)] = data.files
    assert user == 1 and days[TODAY].channels == Counter({1: 1}) and days[TODAY].replies == Counter({1: 2})


def test_is_data_only_skips_whitespace_and_a_byte_order_mark():
    assert not data_file.is_data(b"X{")


def test_describe_replacing(source, target):
    for store in (source, target):
        store.save_tally(Tally(GUILD_ID, "pets", [], "🐾", topic=["pets"]), new=True)
    source.count(source.tally(GUILD_ID, "pets"), A, now=NOW)
    source.save_tally(Tally(GUILD_ID, "food", [], "🍕", topic=["food"]), new=True)
    for user, at in source.agents(GUILD_ID).items():
        target.enlist(GUILD_ID, user, now=at)  # A's file differs: no days here
    source.enlist(GUILD_ID, C, now=NOW)
    target.set_raads(GUILD_ID, B, 10)
    source.set_raads(GUILD_ID, C, 20)
    raw = json.loads(export(source))
    # "food" is skipped and "js" is unchanged; "pets", listed after them, is still described.
    raw["tallies"] = sorted(raw["tallies"], key=lambda t: ["food", "js", "pets"].index(t["name"]))
    target.import_data(
        GUILD_ID, paused_until=None, counts={"js": source.tally_counts(GUILD_ID, "js")}, files=None, raads=None
    )
    raw["x"] = raw["y"] = 1
    changes, notes = data_file.describe(target, GUILD_ID, data_file.load(json.dumps(raw).encode(), today=TODAY), NOW)
    assert changes == [
        f"Pause: none → until <t:{int(NOW + 3600)}:f>",
        "Tally `pets`: counts for 1 person replace the counts for 0 people",
        "Dossiers: 2 files, replacing 1 file this bot has",
        "RAADS-R scores: 2 people, replacing the scores of 1 person",
    ]
    assert notes[:2] == [
        "Ignored, as this bot doesn't know them: `x`, `y`.",
        "Skipped tally `food`: this server has none by that name. Import the settings file first.",
    ]


def test_show_pause():
    assert data_file.show_pause(NOW, NOW) == "none"
    assert data_file.show_pause(NOW + 1, NOW) == f"until <t:{int(NOW + 1)}:f>"
    assert data_file.show_pause(FOREVER, NOW) == "until resumed"
