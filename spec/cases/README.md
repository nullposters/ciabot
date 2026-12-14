# Shared test cases

> Behavior these cases pin down is described in [SPEC.md](../SPEC.md).

These files are test cases that every implementation of the bot must pass. They pin down the two
parts of its behavior that have to agree exactly across languages: **matching** (which words in a
message count as triggers, and whether a message contains a URL) and **redaction** (which of them
get censored, and what the censored message looks like).

| File | What it tests |
| --- | --- |
| [`match.json`](match.json) | The matcher: given terms and a message, which parts of the message match. |
| [`url.json`](url.json) | URL detection for tallies: whether a message contains a URL. |
| [`redact.json`](redact.json) | The redaction engine, driven by scripted random draws, plus the chance curve. |
| [`random_redact.json`](random_redact.json) | Random redaction of messages without trigger words, driven by scripted random draws. **planned (#119)**: Go runs it once section 4.6 is built. |
| [`replay.json`](replay.json) | The text of a replay: the reply quote line and the length limit. |
| [`tally.json`](tally.json) | Tallies: the default tally, which tallies count a message, and how reactions are read. |
| [`embed.json`](embed.json) | Embed fixes: which links are fixed, the fixed links, whether previews are hidden, and fixer hosts. |
| [`embed_replace.json`](embed_replace.json) | Embed fixes that replace the message: the text with its links fixed, and which links have tracking junk. **planned (#110, #114)**: Go runs it once sections 8.5 and 8.6 are built. |
| [`fake_query.json`](fake_query.json) | Fake tracking tokens: which characters of a query are swapped for random ones. **planned (#116)**: Go runs it once section 8.7 is built. |
| [`reactions.json`](reactions.json) | Reactions to people: which reactions a message gets for given draws, and which rules are refused. **planned (#99)**: Go runs it once section 9 is built. |
| [`bulk_words.json`](bulk_words.json) | Adding trigger words in bulk: what is added, skipped and cut off. **planned (#103)**: Go runs it once `words add-bulk` is built. |
| [`exclusions.json`](exclusions.json) | Exclusions: which features a message's author is left out of, and which lists are refused. **planned (#135)**: Go runs it once section 2.4 is built. |
| [`settings_file.json`](settings_file.json) | Settings files: what importing a file changes, and which files are refused. Go skips the cases that set a setting it hasn't built yet (section 2.2 marks them planned). |
| [`dossiers.json`](dossiers.json) | Dossiers: the built-in interests, rendered files, a message's interest from its scores, which server interests are refused, and the examples, reactions and channels of settings files. **planned (#146)**: Go runs it once section 10 is built. |
| [`data_file.json`](data_file.json) | Data files: what importing one changes, and which files are refused. Go skips the cases with dossiers until it has them (#146). |
| [`topics.json`](topics.json) | Topics: the text the model scores, the candidate key words, keyword redaction, which tallies count a message by topic, and topic settings. **planned (#156)**: Go runs it once section 11 is built. |
| [`raads.json`](raads.json) | RAADS-R scores: replies, validation, isolation by server and member, the `take` link, the leaderboard and scores in data files. **planned (#181)** for section 12. |
| [`sync.json`](sync.json) | Sync with other bots: which sync messages a bot applies, what each event does to the server (`cases`), and which bot acts on a message (`acting`). **planned (#193)** for section 13. |

Every implementation's CI must load these files and run every case in them. A missing or unreadable
file is a test failure, not a skip. The Go runners are `impl/go/internal/match/cases_test.go`,
`impl/go/internal/match/url_cases_test.go`, `impl/go/internal/redact/cases_test.go`,
`impl/go/internal/bot/cases_test.go` (replay), `impl/go/internal/bot/tally_cases_test.go`,
`impl/go/internal/bot/transfer_cases_test.go` (settings and data files) and
`impl/go/internal/embed/cases_test.go`; use them as a reference.

**Add a case here when you change matching or redaction behavior.** Language-specific tests (seeded
random generators, statistics, internal APIs) stay in the implementation's own test suite.

All files are UTF-8 JSON, pretty-printed with a 2-space indent. Each has a `"version"` field, which
is `1`. Case names are unique within a file; runners should report each case as its own test named
after it.

## match.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "substring inside a word",
      "terms": [{ "text": "js", "mode": "substring" }],
      "text": "nodejs",
      "want": ["js"]
    }
  ]
}
```

- `terms`: the words or phrases to look for, in order. `mode` is `"word"` or `"substring"`; when it
  is left out the term is matched in word mode.
- `text`: the message.
- `want`: every match in order, each given as the exact substring of `text` that matched
  (original case and whitespace kept). `[]` means nothing matches.

Matches are compared as **strings, not offsets**. Languages count positions differently (bytes,
UTF-16 code units, code points), so comparing the matched text lets every implementation agree
without converting offsets.

## url.json

```json
{
  "version": 1,
  "cases": [
    { "name": "plain link", "text": "see https://x.test/app.js", "want": true }
  ]
}
```

- `text`: the message.
- `want`: whether it contains a URL by the rule in SPEC.md section 3.6: the URL rule of section 3.5
  matching anywhere in the raw text, inside code too.

## redact.json

```json
{
  "version": 1,
  "default_chances": { "base": 20, "escalation": 15, "max": 90 },
  "default_styles": ["[REDACTED]", "..."],
  "chances": [
    { "name": "second word escalates", "n": 1, "want": 35 }
  ],
  "cases": [
    {
      "name": "first word hits at base chance",
      "triggers": [{ "text": "bomb" }],
      "styles": ["[A]", "[B]", "[C]"],
      "text": "a BOMB.",
      "draws": [19, 0],
      "want": { "text": "a `[A]`.", "changed": true, "found": 1, "redacted": 1 }
    }
  ]
}
```

- `default_chances` and `default_styles` are the defaults a new server starts with. An
  implementation's own defaults must equal them. These cases test the trigger-word draws of
  sections 4.2 and 4.3 only: run them with random redaction off (`random_chance` 0), which
  [`random_redact.json`](#random_redactjson) tests.
- `chances` tests the chance curve: the chance, in percent, that trigger occurrence `n` (0-based) is
  redacted, for the given `chances` settings (left out = `default_chances`).
- `cases` tests redaction:
  - `triggers`: like `terms` in `match.json`.
  - `chances`: `base`, `escalation` and `max`, all three required when present. Left out =
    `default_chances`.
  - `styles`: the replacement styles. Left out = `default_styles`.
  - `text`: the message.
  - `draws`: the random numbers the engine receives, in order (see below).
  - `want`: the result. `text` is the censored message (the input unchanged when nothing was
    redacted), `changed` is whether at least one occurrence was redacted, `found` is how many
    trigger occurrences the message has, and `redacted` is how many of them were redacted.

Strings use the JSON escape `\u200b` for the zero-width space so it is visible in the file.

### Chance formula

Trigger occurrence `n` (0-based, in message order, counting every occurrence of every trigger) is
redacted with chance

```
min(base + n * escalation, max), then clamped to 0..100
```

in percent. With the defaults that is 20%, 35%, 50%, 65%, 80%, then 90% for every further
occurrence.

### Draw protocol

Each draw is an integer. The engine asks its random source for numbers in exactly this order:

1. Find the trigger occurrences in the message (the matching rules of `match.json`). If there are
   none, take **no draws** and return the message unchanged.
2. For each occurrence `n`, in message order, take the next draw `d`, an integer in `[0, 100)`.
   The occurrence is redacted if and only if `d < chance(n)`.
3. When an occurrence is redacted, take the next draw right away as the style index, an integer in
   `[0, len(styles))`, before moving on to the next occurrence.

A runner feeds the case's `draws` to the engine in place of its random source. The case fails if
the engine asks for a draw after they have run out, if a draw is out of range for what the engine
asked for (`[0, 100)` for a roll, `[0, len(styles))` for a style), or if any draws are left unused
at the end.

### Replacement rules

These are what the expected `want.text` values encode:

- A redacted occurrence is replaced by its style wrapped in backticks: `` `[A]` ``. Only the matched
  part is replaced (for a substring trigger, the rest of the word stays).
- Backticks inside a style are removed and the style is trimmed; a style that is empty after that
  becomes `[REDACTED]`.
- A zero-width space (`\u200b`) is put between a replacement and any backtick directly before or
  after it, including another replacement's, so code spans don't merge.

## random_redact.json

```json
{
  "version": 1,
  "default_chances": { "random": 50, "random_word": 800 },
  "cases": [
    {
      "name": "picked: the words that win their roll are redacted",
      "styles": ["[A]", "[B]"],
      "text": "just a normal message",
      "draws": [49, 799, 800, 0, 9999, 0, 1],
      "want": "`[A]` a `[B]` message"
    }
  ]
}
```

Tests SPEC.md section 4.6 (**planned (#119)**): the whole cover-up decision for one message, trigger
words first and random redaction when there are none.

- `default_chances`: `random_chance` and `random_word_chance` for a new server, in hundredths of a
  percent. An implementation's own defaults must equal them.
- `chances`: `random` and `random_word`, both required when present. Left out =
  `default_chances`. The trigger-word chances are always `redact.json`'s `default_chances`.
- `triggers`: like `terms` in `match.json`. Left out = none.
- `styles`: the replacement styles. Left out = `redact.json`'s `default_styles`.
- `text`: the message.
- `draws`: the random numbers the engine receives, in order: the trigger-word draws of
  `redact.json`, then, only when the message has no trigger occurrence and `random_chance` isn't 0,
  the pick (`[0, 10000)`), one roll per word (`[0, 10000)`), the fallback word when no roll won
  (`[0, number of words)`), and one style per picked word (`[0, len(styles))`). Runners check them
  as for `redact.json`: none missing, none out of range, none left over.
- `want`: the censored message, or `null` when the message is left alone.

## replay.json

```json
{
  "version": 1,
  "max_length": 2000,
  "cases": [
    {
      "name": "reply to a webhook or unknown author: link only",
      "censored": "a `[CLASSIFIED]` b",
      "reply": { "guild_id": "1", "channel_id": "2", "message_id": "3" },
      "want": "> ↪ Replying to https://discord.com/channels/1/2/3\na `[CLASSIFIED]` b"
    }
  ]
}
```

Each case builds the text of one replay (SPEC.md section 4.5) from an already censored message.

- `censored`: the censored text. Instead of it, `censored_repeat` gives `unit` repeated `count`
  times, to build long texts without long lines.
- `reply`: the replied-to message, when the original was a reply. IDs are strings (they don't fit
  in a JSON number everywhere). `author_id` is left out when the author is unknown or a webhook.
- Exactly one of:
  - `want`: the replay text;
  - `want_length`: the replay text's length in code points (for long texts);
  - `too_long: true`: the replay is longer than `max_length` code points, so the message is left
    alone.

## tally.json

```json
{
  "version": 1,
  "default_tallies": [
    {
      "name": "js",
      "words": [{ "text": "js", "mode": "substring" }],
      "reaction": "🇧🇦🇩",
      "header": "Biggest JS enjoyers",
      "cooldown_s": 0,
      "skip_urls": true
    }
  ],
  "counting": [
    {
      "name": "js skips a message with a URL",
      "tallies": [{ "name": "js", "words": [{ "text": "js", "mode": "substring" }], "skip_urls": true }],
      "text": "see https://x.test/app.js",
      "want": []
    }
  ],
  "reactions": [
    { "name": "word in letter emoji", "reaction": "🇧🇦🇩", "want": ["🇧", "🇦", "🇩"] },
    { "name": "plain text", "reaction": "bad", "invalid": true }
  ]
}
```

- `default_tallies`: the tallies every new server starts with (SPEC.md section 5.2). An
  implementation's own defaults must equal them. `cooldown_s` is in seconds.
- `counting` tests which tallies count a message (SPEC.md section 5.3, without the cooldown):
  - `tallies`: the server's tallies, in order. `words` are like `terms` in `match.json`;
    `skip_urls` left out means `false`. Fields that don't affect counting may be left out.
  - `text`: the message.
  - `want`: the names of the tallies that count it, in the order of `tallies`. A tally counts a
    message at most once, so no name appears twice.
- `reactions` tests how a reaction value is read (SPEC.md section 5.5). Exactly one of:
  - `want`: the reactions added, in order. A custom emoji is given as written (`<:name:id>`);
    how it is sent to Discord is up to the implementation.
  - `invalid: true`: the value is refused.

## embed.json

```json
{
  "version": 1,
  "default_rules": [{ "site": "instagram.com", "host": "kkinstagram.com", "keep_query": false, "upload": true }],
  "cases": [
    {
      "name": "a reel, as shared from the app",
      "text": "https://www.instagram.com/reel/DgtXpWsukeY/?avpt=dTh0bmJrdGt2dmFk",
      "want": ["https://kkinstagram.com/reel/DgtXpWsukeY/"],
      "hide_previews": true,
      "upload": ["https://www.instagram.com/reel/DgtXpWsukeY/"]
    },
    {
      "name": "no rules",
      "rules": [],
      "text": "https://instagram.com/p/AbC",
      "want": [],
      "hide_previews": false
    }
  ],
  "sites": [
    { "name": "a pasted URL", "value": "https://www.instagram.com/reel/x/", "want": "instagram.com" },
    { "name": "one label", "value": "localhost", "invalid": true }
  ],
  "hosts": [
    { "name": "the site itself", "site": "instagram.com", "value": "instagram.com", "invalid": true }
  ]
}
```

- `default_rules`: the `embed_fixes` rules every new server starts with (SPEC.md section 8.1), in
  order. An implementation's own defaults must equal them.
- `cases` tests SPEC.md sections 8.2 and 8.3, steps 1 and 4:
  - `rules`: the server's rules, in order; `keep_query` and `upload` left out mean `false`.
    `rules` left out means `default_rules`.
  - `text`: the message.
  - `want`: the fixed links the reply would hold, in order. `[]` means no reply.
  - `hide_previews`: whether the message's previews are hidden after the reply. Always `false`
    when `want` is empty.
  - `upload` (optional; tests SPEC.md section 8.8, steps 1 and 2): the links whose videos the bot
    fetches, in order, as it fetches them. `[]` means none. Left out, it isn't checked. Whether a
    fetch works isn't tested here: an uploaded link still appears in `want`, since that is its
    fallback.
- `sites` and `hosts` test how what a mod types is read (SPEC.md section 8.4). A `hosts` case
  names the rule's `site`. Exactly one of:
  - `want`: the value as stored.
  - `invalid: true`: the value is refused.

## embed_replace.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "punctuation after the link stays",
      "text": "(see https://x.com/user/status/1?s=20).",
      "want": "(see https://fxtwitter.com/user/status/1)."
    }
  ]
}
```

Tests SPEC.md section 8.5, step 1:

- `rules`: the server's rules, as in `embed.json`. Left out, they are `embed.json`'s
  `default_rules`.
- `text`: the text the bot starts from: the message, or its censored text.
- `want`: the fixed text, or `null` when no link was fixed (the message isn't replaced for embed
  fixes).

The `tracking` section tests SPEC.md section 8.6: `rules` and `text` as above, and `want` is whether
a link in `text` has tracking junk (**planned (#114)**).

In both sections, fixed links are written as section 8.2 makes them, before a query that the rule
doesn't keep is swapped for a fake one (section 8.7), which is what `fake_query.json` tests.

## fake_query.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "an instagram share token",
      "query": "?igsh=MzRlODBiNWFlZA==",
      "mask": "------AaAaAAAaAAAaAA--"
    }
  ]
}
```

Tests SPEC.md section 8.7 (**planned (#116)**). The fake is random, so a case says what it must
look like rather than what it is:

- `query`: a link's query, with its `?`.
- `mask`: one character per character (Unicode code point) of `query`. `-`: the fake has the same
  character there. `a`, `A`, `0`: the fake has a lowercase letter `a`-`z`, an uppercase letter
  `A`-`Z`, or a digit `0`-`9` there.

A runner fakes `query` and checks the result against `mask`: the same length, and every position as
the mask says. Checking that the draws are uniform and independent is up to each implementation's
own tests.

## reactions.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "a roll below the chance reacts",
      "rules": [{ "user": "200", "reaction": "🇱🇮🇧", "chance": 20 }],
      "author": "200",
      "draws": [19],
      "want": ["🇱🇮🇧"]
    }
  ],
  "invalid": [
    { "name": "zero chance", "rules": [{ "user": "200", "reaction": "👀", "chance": 0 }] }
  ]
}
```

- `cases` tests SPEC.md section 9.2:
  - `rules`: the server's `reactions` rules, in order. User IDs are strings, since they don't fit
    every language's JSON numbers.
  - `author`: the message's author.
  - `tallies`: the message's tally reactions, as stored (section 5.3). Left out means none.
  - `draws`: the results of the `IntN(100)` draws, in order. A runner must use exactly these: one
    left over, or one too few, fails the case.
  - `want`: the reactions added, in order, as stored. `[]` means none.
- `invalid` tests SPEC.md section 9.1: each `rules` list, as a whole, must be refused.

## bulk_words.json

```json
{
  "version": 1,
  "max_words": 1000,
  "cases": [
    {
      "name": "adds in order, skipping what's listed, repeated or empty",
      "words": [{ "text": "glow" }],
      "input": " nuke,, dirty   bomb ,GLOW, Nuke,black site,",
      "want": {
        "words": [{ "text": "glow" }, { "text": "nuke" }, { "text": "dirty bomb" }, { "text": "black site" }],
        "added": 3, "already_listed": 1, "repeated": 1, "too_long": 0, "cut": 0, "last": "black site"
      }
    }
  ]
}
```

Tests `/cia-admin words add-bulk` (SPEC.md section 6.1).

- `max_words`: the limit on trigger words (section 2.2). An implementation's must equal it.
- `words`: the server's trigger words before, like `terms` in `match.json`. Left out = none.
- `fill`: that many more trigger words before, `w0`, `w1` and so on, in word mode, after `words`.
- `input`: the `words` option as typed; `match`: the `match` option, `"word"` when left out.
- `want`: `added`, `already_listed`, `repeated`, `too_long` and `cut` count the entries of each
  kind, and `last` is the text of the last word added (`null` for none). `words`, when given, is
  the whole list after, in order; `count`, when given, is its length.

## settings_file.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "words replace every trigger word",
      "file": "format = 1\n[words]\nword = [\" dirty   bomb \", \"nuke\"]\n",
      "want": {
        "settings": { "words": { "word": ["dirty bomb", "nuke"], "substring": [] } },
        "ignored": []
      }
    },
    { "name": "no format", "file": "enabled = true\n", "invalid": true }
  ]
}
```

Tests settings files (SPEC.md section 2.3). Each case imports `file` into a new server: the
defaults of section 2.2 and the default tally of section 5.2. With no guild to check against,
section 2.3 step 6 (channels and stickers the server doesn't have) doesn't apply.

- `invalid: true`: the file MUST be refused.
- `want`: the file is accepted. Then the server is exported (section 2.3), and:
  - `settings`: each key given has exactly this value in the export. Keys not given aren't checked.
  - `tallies`: when given, the export's `tallies` is exactly this.
  - `ignored`: the paths of the ignored keys, sorted.

## exclusions.json

```json
{
  "version": 1,
  "cases": [
    {
      "name": "a role the author has",
      "exclusions": [{ "role": "55", "features": ["embeds"] }],
      "author": "100",
      "roles": ["55", "66"],
      "want": ["embeds"]
    }
  ],
  "invalid": [{ "name": "no features", "exclusions": [{ "user": "100", "features": [] }] }],
  "valid": [
    {
      "name": "a user and a role with the same ID",
      "exclusions": [{ "user": "100", "features": ["tallies"] }, { "role": "100", "features": ["embeds"] }]
    }
  ]
}
```

- `cases` tests SPEC.md section 2.4: `exclusions` is the server's list, each entry with one of
  `user` or `role`; `author` is the message's author and `roles` the roles they have. IDs are
  strings, as in `reactions.json`. `want` is the features the author is excluded from, sorted.
- `invalid` tests section 2.2: each `exclusions` list, as a whole, must be refused.
- `valid`: each list must be accepted.

## dossiers.json

```json
{
  "version": 1,
  "built_in_interests": [{ "interest": "gaming", "examples": ["video games", "playing games", "gaming", "boss fight"] }],
  "files": [
    {
      "name": "a full file",
      "agent": "123456789012345678",
      "display_name": "Agent Smith",
      "days_enlisted": 30,
      "totals": {
        "messages": 40,
        "scored": 40,
        "redactions": 2,
        "hours": { "23": 30, "12": 10 },
        "interests": { "pets": 20, "food": 5 },
        "channels": { "500": 30, "501": 10 },
        "replies": { "223456789012345678": 3 }
      },
      "top_tally": ["js", 12],
      "want": "**FILE #5678 — AGENT SMITH** · Clearance: RESTRICTED\n• Interests: pets 50% · food 13%\n…"
    }
  ],
  "closest": [{ "name": "a tie goes to the first listed", "interests": ["pets", "food"], "scores": [0.4, 0.4], "want": "pets" }],
  "invalid_interests": [{ "name": "a built-in interest, another case", "interests": ["Pets"] }],
  "valid_interests": [{ "name": "a phrase", "interests": ["elden ring"] }]
}
```

- `built_in_interests` is SPEC.md section 10.3's table, in order. An implementation's built-in
  interests and their examples must be exactly these.
- `files` tests section 10.4: render the file and compare it with `want` exactly.
  - `agent` is the user ID (a string). `display_name` is the name as shown, with no Markdown in
    it, so it needs no escaping.
  - `days_enlisted` is whole days.
  - `totals` are summed over the window. Keys left out are zero or empty. `hours` maps an hour
    (0–23, as a string) to its messages. `channels` and `replies` map IDs (strings) to counts.
  - `interests` (default empty) is the server's `dossier_interests`.
  - `topic_model` is the `<state>` when the implementation has no model ready (default: it has
    one, or the case doesn't depend on it).
  - `top_tally` is the person's highest tally count as `[name, count]`, or left out for none.
- `closest` tests section 10.3: given each interest's score, `want` is the message's interest, or
  `null` for none.
- `invalid_interests` tests section 2.2: each `dossier_interests` list must be refused as a whole.
- `valid_interests`: each list must be accepted.
- `settings_files` tests the dossier settings of sections 2.2, 2.3 and 10.3 through settings files.
  Starting from a server with the default settings that has every channel, `before` (when given)
  and then `file` are imported. With `"invalid": true`, `file` MUST be refused and change nothing.
  Otherwise an export MUST then write `want`'s `dossier_interests`, `dossier_examples`,
  `dossier_reactions` and `dossier_channels`, as JSON values of the TOML (an empty array for
  what an export leaves out). `left_out` (default empty) lists the keys whose entries the import
  left out (section 2.3, step 6), which the reply says. `examples_of`, when given, maps some of the
  server's own interests to the examples a message is scored against (section 10.3).

## data_file.json

```json
{
  "version": 1,
  "imports": [
    {
      "name": "a tally's counts are replaced",
      "before": { "tallies": { "js": [{ "user": "323456789012345678", "count": 4, "last": 1764999900 }] } },
      "file": { "ciabot_data": 1, "tallies": [{ "name": "js", "counts": [] }] },
      "now": 1765000000,
      "want": { "pause": null, "tallies": { "js": [] }, "dossiers": [], "skipped": [], "ignored": [] }
    }
  ],
  "invalid": [
    { "name": "a newer format", "file": { "ciabot_data": 2 } },
    { "name": "not JSON", "text": "{\"ciabot_data\": 1," }
  ]
}
```

Tests data files (SPEC.md section 2.5). `now` is the time of the import in Unix seconds; today is
`now` divided by 86400, rounded down (section 10.2).

- `imports`: the server starts with `before`, written like a data file's keys: `pause` (left out
  means not paused), `tallies` as a map from tally name to its counts, and `dossiers`. The server
  has exactly the tallies named in `before.tallies`, with those counts. Then `file` is imported, and
  the server MUST end up as `want`:
  - `pause`, `tallies` (every tally of the server, as a map) and `dossiers` (everyone enlisted)
    are what an export would write. Compare counts in any order of users,
    dossiers in any order of people, and days in any order. `want` writes every key of a day's
    `totals`; a key left out is zero or empty. Compare times (`pause`, `last`, `enlisted`)
    rounded down to the whole second, as section 2.5 lets an implementation keep them.
  - `skipped`: the tallies in the file that the server doesn't have, sorted.
  - `ignored`: the paths of the ignored keys, in any order.
- `invalid`: the file MUST be refused. It is given as JSON in `file`, or as raw text in `text`
  when it isn't valid JSON. Today is 1765000000 divided by 86400, as above.

Until it has dossiers (section 10), an implementation ignores the `dossiers` key, so it skips the `imports` cases with `dossiers` in
`before` or `file`, and the `invalid` cases with `dossiers` in `file`.

## topics.json

```json
{
  "version": 1,
  "stopwords": ["a", "about", "lol"],
  "default_threshold": 35,
  "plain_text": [{ "name": "links are left out", "text": "look at https://x.test/a", "want": "look at", "scored": true }],
  "candidates": [
    { "name": "spans merge by key", "text": "The CAT, the cat’s cat", "want": [{ "key": "cat", "spans": ["CAT", "cat"] }, { "key": "cat's", "spans": ["cat’s"] }] }
  ],
  "keyword_redact": [
    {
      "name": "the key word goes, and the others that win their roll",
      "styles": ["[A]", "[B]"],
      "text": "my cat knocked the coffee over",
      "ranking": ["cat", "knocked", "coffee"],
      "draws": [0, 800, 0, 0, 1],
      "want": "my `[A]` knocked the `[B]` over"
    }
  ],
  "counting": [
    { "name": "a topic counts at its threshold", "tallies": [{ "name": "pets", "topic": ["cat", "dog"] }], "text": "my kitten bit me", "scores": { "pets": 0.35 }, "want": ["pets"] }
  ],
  "invalid_tallies": [{ "name": "no words and no topic", "tally": { "name": "x" } }],
  "valid_tallies": [{ "name": "a topic and no words", "tally": { "name": "x", "topic": ["cat"] } }],
  "settings_files": [{ "name": "random_mode", "file": "format = 1\nrandom_mode = \"keywords\"\n", "want": { "settings": { "random_mode": "keywords" }, "ignored": [] } }]
}
```

Tests SPEC.md section 11 and the parts of sections 2.3, 4.6 and 5 that use it (**planned
(#156)**). The model itself isn't tested: its scores differ a little between runtimes, so a case
gives the scores or the ranking the model would produce, and tests everything around them.

- `stopwords` is section 11.3's list. An implementation's stopwords must be exactly these.
- `default_threshold` is a new topic's threshold. An implementation's default must equal it.
- `plain_text` tests section 11.2: `want` is the text the model scores, and `scored` is whether
  the message has enough words to be scored at all.
- `candidates` tests section 11.3: the message's candidate key words in order of their first
  span. `spans` are each place the key appears, as written in the message, in message order.
- `keyword_redact` tests keyword mode (section 4.6):
  - `ranking` is the candidates' keys as the model ranks them, highest first. It is always the
    same keys as `candidates` gives for `text`, so a runner can check that. `null` means no model
    is ready, so the message gets random words, as in `random_redact.json`.
  - `styles`, `chances`, `triggers` and `text` are as in `random_redact.json`. The random mode is
    `keywords`.
  - `draws`: the trigger-word draws, then, only when the message has no trigger occurrence and
    `random_chance` isn't 0, the pick (`[0, 10000)`), one roll for each candidate after the first,
    in rank order (`[0, 10000)`), and one style per redacted span, in message order
    (`[0, len(styles))`). Without a ready model or a candidate, the draws are
    `random_redact.json`'s. Runners check them as for `redact.json`.
  - `want`: the censored message, or `null` when the message is left alone.
- `counting` tests section 5.3 with topics:
  - `tallies` are the server's tallies: `name`, `words` (like `terms` in `match.json`; left out
    means none), `topic` (its examples; left out means none), `threshold` (left out means the
    default) and `skip_urls` (left out means false).
  - `scores` maps each tally the model is asked about to its score (from -1 to 1). The runner
    MUST check that the model is asked about exactly these tallies, and asked nothing when the
    message is too short to score. `null` means no model is ready.
  - `want` is the tallies that count the message, in the server's order.
- `invalid_tallies`: each tally, written as in `counting`, MUST be refused (section 5.1).
- `valid_tallies`: each tally MUST be accepted.
- `settings_files` are cases in `settings_file.json`'s format, for the topic keys (section 2.3).
  They're here, not in `settings_file.json`, so that an implementation without topics can still
  run all of that file.

## `raads.json`

Each case starts with an empty store. Run its `steps` in order against the same store. A step
gives the `server` and `user` IDs, the `command` under `/cia raads` and, for `set`, the raw `score`
argument. Pass malformed inputs directly to the handler when Discord would reject them first.
Check the exact reply text (`want`) and the `ephemeral` flag on every step. Later reads check the
effects of earlier writes and refusals. A case with a `link` runs with `CIABOT_RAADS_URL` set to it;
without one, the variable is unset.

`links` checks reading `CIABOT_RAADS_URL`: each entry's raw `value` either gives the link `want`
(`""` for no link) or, with `"invalid": true`, stops the bot at startup.

A `leaderboard` step (section 12.1, **planned (#187)**) passes no options. Its replies are
ephemeral like the others, and their mentions MUST NOT ping anyone.

`data_files` checks the `raads` key of a data file (section 2.5). The server starts with the
scores in `before`, a map from user ID to score (none when left out), in server `1`. Then `file` is
imported, and the server MUST end up with exactly the scores in `want`, which an export MUST also
write as `raads` (in any order). `ignored` lists the ignored key paths (none when left out). With
`"invalid": true` the file MUST be refused and no score changes. Go's data file runner
(`data_file.json`) doesn't know `raads` yet, which is why these cases live here.

## `sync.json`

Each case applies sync messages (section 13.4) to server `1`, from a bot whose own user ID is
`self` and whose `CIABOT_SYNC_PEERS` is `peers`, at the time `now` (Unix seconds; "today" is its
day). The server starts as `before`, written like the `imports` of `data_file.json`: `pause`,
`tallies` as a map from tally name to its counts, and `dossiers`. The server has exactly the
tallies named in `before.tallies`, each with that name as its one word. `raads` maps user IDs to
their scores. `counted` lists the `[tally, message ID]` pairs the bot has counted, and `recorded`
the message IDs it has recorded.

Then each of `messages` is read in order, as a message in the sync channel with ID `id` from the
user `author`, with a `sync.json` attachment holding `file` (as JSON) or `text` (as is). The
message IDs are real Discord IDs, so the time a message was sent is in them. Afterwards the server
MUST be as `want` says: `pause`, `tallies` (every tally of the server, as a map), `dossiers`
(everyone enlisted) and `raads` (every score, as a map) are compared as `data_file.json` compares
them, and each key in `settings`, when given, has this value in an export of the settings file.
Applying sync messages sends none.

Each case in `acting` picks the bot that acts on a message (section 13.6). The bot's own user ID is
`self`, its `CIABOT_SYNC_ACT` is `act` and its `CIABOT_SYNC_PEERS` is `peers`. `statuses` maps the
user IDs of the bots that are members of the synced server, other than this one, to their status
there: `online`, `idle`, `dnd` or `offline`. A message with ID `message` arrives, and the bot that
acts on it MUST be `want`, or no bot for `null`. This bot acts on the message exactly when `want`
is `self`.

