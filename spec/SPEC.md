# CIABot behavior spec

This is the language-neutral contract every CIABot implementation follows. It describes what the bot
does, not how any one implementation is built. `impl/go/` is the mainline implementation and the
only one that runs as the production bot; other implementations follow the same rules.

Sections marked **planned (#NN)** describe agreed behavior that the mainline has not built yet. They
are part of the contract, but details may still change when the issue lands; the PR that builds
them updates this file.

## 1. Purpose, scope and conformance

CIABot is a joke Discord bot. It watches messages for trigger words, and every so often "the
government" deletes a message and replays a censored copy under the author's name and avatar. It
also keeps per-word reaction tallies with leaderboards, and joke files on people who ask for one.
An optional local language model lets it tell what a message is about (section 11).
Everything is configurable per server.

Out of scope for this spec: storage engine, logging format, process supervision, deployment.

**Conformance.** An implementation is complete when it:

1. passes every case in [`spec/cases/`](cases/) (format and the random draw protocol are described
   in [`spec/cases/README.md`](cases/README.md)), and
2. implements the behaviors in this document.

MUST, MUST NOT and SHOULD carry their usual meaning (RFC 2119). Anything not stated is up to the
implementation, as long as users can't tell the difference.

Terms used below:

| Term | Meaning |
|---|---|
| server | a Discord guild |
| mod | a member allowed to use mod commands (see section 6) |
| term | one trigger word, tally word or phrase, with a match mode |
| rune | a Unicode code point |
| `IntN(n)` | one draw from the random source: a uniform integer in `[0, n)` |

## 2. Configuration

### 2.1 Environment variables

Process-wide configuration comes only from the environment.

| Variable | Required | Meaning |
|---|---|---|
| `DISCORD_TOKEN` | yes | Bot token. Surrounding whitespace is trimmed. Missing or blank: the bot MUST refuse to start. The token MUST NOT be logged or printed. |
| `CIABOT_DB` | no | Where the implementation keeps its data (for a file-based store, the file path). Default: `$STATE_DIRECTORY/ciabot.db` when `STATE_DIRECTORY` is set (the first entry if it is a list), else `./ciabot.db`. Implementations with a non-file store SHOULD still honor this variable as their data location. |
| `CIABOT_DEV_GUILD_ID` | no | A server ID. When set, slash commands are registered in that one server only (appears instantly) instead of globally. When unset, once per run for each server the bot is in or joins, remove any server-only slash commands the bot still has there (left over from running with this set), so commands don't show twice; servers with none are not written to. Not a valid non-zero ID: refuse to start. |

| `CIABOT_COMMAND_NAME` | no | The name of the bot's own commands (section 6): `/<name>` for anyone and `/<name>-admin` for mods. Default: `cia`. Surrounding whitespace is trimmed and the value is lowercased; it MUST then be 1 to 26 of `a-z`, `0-9`, `-`, `_` (Discord's 32-character limit, leaving room for `-admin`), and MUST NOT be `tally` or `leaderboard`. One name for every server the bot is in. |
| `CIABOT_SYNC_CHANNEL` | no | The ID of a private text channel in the server to sync with other bots (section 13). Set with `CIABOT_SYNC_PEERS`, or neither: one without the other, or a value that isn't a valid non-zero ID, refuses to start. |
| `CIABOT_SYNC_PEERS` | no | The user IDs of the other bots to sync with (section 13), comma-separated, with whitespace around each trimmed. At least one, each a valid non-zero ID, at most 25. |
| `CIABOT_SYNC_ACT` | no | Whether this bot takes turns acting on messages in the synced server (section 13.6): `true` (the default) or `false`, any case, with surrounding whitespace trimmed. Anything else refuses to start. Ignored without `CIABOT_SYNC_CHANNEL`. |
| `CIABOT_SYNC_ROLE_GUILD` | no | Expected server ID for the opt-in role handshake (section 13.7). The configured sync channel must belong to this server. |
| `CIABOT_SYNC_ROLE_PEERS` | no | Optional comma-separated bot user IDs trusted for role announcements. Defaults to `CIABOT_SYNC_PEERS`. |
| `CIABOT_SYNC_ROLES` | no | Comma-separated role names to announce in the sync channel, or `none` to observe. Set with `CIABOT_SYNC_ROLE_GUILD` and the existing sync channel and peer settings. |
| `CIABOT_RAADS_URL` | no | A web page where people can take the RAADS-R, which `/cia raads take` links to (section 12). Surrounding whitespace is trimmed. Empty or unset: no link. Otherwise it MUST start with `https://` (any case) followed by at least one rune, have no whitespace, `<` or `>`, and be at most 500 runes. One link for every server the bot is in. |

Invalid configuration MUST stop the bot at startup with a clear message naming the bad variable.

### 2.2 Per-server settings

Each server has its own settings, stored by the implementation in any engine it likes. The first
time the bot sees a server (on connect or on join) and has nothing stored for it, it MUST store the
defaults below and the default tallies (section 5.2). If the server already has settings, nothing
is re-seeded, so a deleted default tally stays deleted.

| Setting | Type | Default | Rules |
|---|---|---|---|
| `enabled` | bool | `true` | Off: no redaction at all. |
| `base_chance` | int % | `20` | 0–100. |
| `escalation` | int % | `15` | 0–100. |
| `max_chance` | int % | `90` | 0–100, and not below `base_chance`. |
| `random_chance` | int, hundredths of a percent | `50` (0.5%) | 0–10000. The chance that a message without trigger words gets words redacted anyway (section 4.6). 0 turns that off. |
| `random_word_chance` | int, hundredths of a percent | `800` (8%) | 0–10000. The chance that each word of such a message is redacted (section 4.6). |
| `random_mode` | `words` / `keywords` | `words` | What random redaction picks: random words, or the message's key words when the topic model is ready (sections 4.6 and 11). |
| `bypass_prefix` | string | `>>` | At most 10 runes, no leading or trailing whitespace. A message starting with it is left alone entirely (section 4.1, item 3). Empty turns the bypass off. |
| `words` | list of terms | empty | Trigger words. At most 1000, each at most 100 runes, not blank, no leading or trailing whitespace, mode `word` or `substring`, no duplicates compared case-insensitively. |
| `styles` | list of strings | the 15 default styles (section 4.4) | 1–50 entries, each at most 100 runes, not blank, no backtick, no exact duplicates. |
| `channel_mode` | `all` / `allow` / `deny` | `all` | `all` ignores the channel list. |
| `channels` | list of channel IDs | empty | At most 500, no zero IDs, no duplicates. |
| `channels_cover` | `redaction` / `everything` | `redaction` | What the channel list covers: redaction only, or everything the bot does (section 4.1, item 6). |
| `paused_until` | timestamp | none | Redaction paused until then. |
| `paused_forever` | bool | `false` | Redaction paused until resumed. |
| `tallies_enabled` | bool | `true` | Off: tallies don't count and don't react (section 5.3); tallies and counts are kept. Independent of `enabled`. |
| `embeds_enabled` | bool | `true` | Off: no embed fixes (section 8); the rules are kept. Independent of `enabled`. |
| `embeds_mode` | `reply` / `replace` | `replace` | How embed fixes are delivered: a reply with the fixed links (section 8.3), or a replay of the message with its links fixed (section 8.5). A server whose settings were stored before this setting existed gets `reply`. |
| `tracking_sticker` | sticker ID | none | One of the server's stickers, sent when a fixed link had tracking junk (section 8.6). None turns that off. |
| `tracking_sticker_chance` | int % | `100` | 1–100. The chance that a message with tracking junk gets the sticker (section 8.6). |
| `tracking_sticker_cooldown` | whole seconds | `0` | 0 (off) to 7 days. How long after getting the sticker a person can't get it again (section 8.6). |
| `embed_fixes` | list of rules | the default rules (section 8.1) | The embed-fix rules of section 8.1: at most 20, no two for the same site. A server whose settings were stored before this setting existed gets the default. |
| `reactions` | list of rules | empty | The reaction rules of section 9.1: at most 25, no two with the same user and reaction. |
| `reactions_enabled` | bool | `true` | Off: no reactions to people (section 9); the rules are kept. Independent of `enabled`. |
| `exclusions` | list of entries | empty | Users and roles left out of features (section 2.4). At most 500. Each is a user ID or a role ID (not zero, and not the server's own ID, which is its @everyone role) with a non-empty set of features from `redaction`, `tallies`, `embeds`, `reactions` and `dossiers`. No two entries for the same user, or for the same role. |
| `dossiers_enabled` | bool | `false` | On: people can enlist for dossiers, and enlisted people's messages are recorded (section 10). Off: neither, and files can't be viewed; they are kept. |
| `dossier_interests` | list of strings | empty | The server's own dossier interests (section 10.3), after the built-in ones. At most 20, each 1 to 40 runes, no leading or trailing whitespace, no duplicates and none equal to a built-in interest, compared case-insensitively. |
| `dossier_examples` | list of entries | empty | Examples for the server's own interests (section 10.3). Each entry names one of `dossier_interests`, at most one entry for each, and has 1 to 8 examples, each 1 to 100 runes, not blank, no leading or trailing whitespace, no exact duplicates. |
| `dossier_reactions` | list of entries | empty | Reactions for interests (section 10.5). Each entry names an interest of the server (built in, or one of `dossier_interests`), at most one entry for each, and has a reaction read as in section 5.5. |
| `dossier_channels` | list of channel IDs | empty | The channels dossiers record in (section 10.2); empty for every channel. At most 50, no zero IDs, no duplicates. |

A change that breaks any rule MUST be rejected as a whole; nothing is saved. Two concurrent changes
to one server's settings MUST NOT overwrite each other (each applies to the latest saved state).
There are no default trigger words: mods add their own. An entry of `dossier_examples` or
`dossier_reactions` names its interest compared case-insensitively, and is kept with the interest's
own spelling.

Redaction is **paused** at time `now` when `paused_forever` is true or `now < paused_until`.

### 2.3 Settings files

`/cia-admin export` and `/cia-admin import` (section 6.1) move a server's
settings and tallies through a file: a UTF-8 [TOML 1.0](https://toml.io/en/v1.0.0) document of at
most 256 KiB. Its top-level keys:

| Key | TOML type | Holds |
|---|---|---|
| `format` | integer | `1`. Required. |
| each setting of section 2.2 except `words`, `paused_until` and `paused_forever` | as below | The setting, under its own name and in its own unit. |
| `words` | table | The trigger words: `word` and `substring`, each an array of strings, the words in that match mode. |
| `tallies` | array of tables | The tallies (section 5.1), one table each. |

Settings are booleans, integers (whole percents, hundredths of a percent, whole seconds, as section
2.2 gives each) or strings, as section 2.2 types them, with these exceptions: `channels` is an array
of integer IDs; `tracking_sticker` is an integer ID, with `0` meaning none; `styles` is an array of
strings. `embed_fixes` is an array of tables with `site` and `host` (strings, read as in section
8.4), and `keep_query` and `upload` (booleans, default `false`). `reactions` is an array of tables
with `user` (integer ID), `reaction` (string, read as in section 5.5) and `chance` (integer, default
`100`). `exclusions` is an array of tables, each with one of `user` or `role` (an
integer ID) and `features` (an array of feature names, default all of them). `dossier_interests`
is an array of strings, `dossier_examples` an array of tables with
`interest` (string) and `examples` (array of strings), `dossier_reactions` an array
of tables with `interest` and `reaction` (strings, the reaction read as in section 5.5), and
`dossier_channels` an array of integer IDs. A tally's table has `name`
(string, read as in section 6.2), `reaction` (string), `header` (string, default empty), `cooldown`
(integer seconds, default `0`), `skip_urls` (boolean, default `false`), `words` (a table as
above, default empty), and `topic` (an array of strings, default empty) and
`topic_threshold` (integer percent, default `35`). A tally's `topic` examples are read as section
6.2 reads them, except that a blank example refuses the file.

**Exporting** writes every key above with the server's current values, lists in their stored order
(`channels` and `dossier_channels` ascending, `dossier_examples` and `dossier_reactions` in the
order of the server's interests (section 10.3), an exclusion's `features` in the order `redaction`, `tallies`, `embeds`,
`reactions`, `dossiers`), every table key included. It MAY start with comment lines. An export MAY leave out
`random_mode` when it is `words`, and a tally's `topic` and `topic_threshold` when it has no
topic. Tally counts, the pause and anything not in the table above are never written.

**Importing** applies a file to the server's latest saved settings:

1. A key left out keeps its value. A key that's there replaces that setting whole: `words` replaces
   every trigger word (a mode left out of the table has none), `styles` every style, and so on.
2. `tallies` makes the server's tallies exactly those listed, matched by name: a listed tally that
   exists keeps its counts, even if its settings change; a tally not listed is deleted with its
   counts. Without `tallies`, the tallies stay as they are.
3. A table in `embed_fixes`, `reactions`, `dossier_examples`, `dossier_reactions` or `tallies` is
   complete: its keys left out take the defaults above. `site` and `host`, `user` and `reaction`,
   both keys of a `dossier_examples` or `dossier_reactions` table, and a tally's `name` and
   `reaction` are required.
4. Keys the implementation doesn't know, at any level, are ignored and listed in the reply by their
   path, like `tallies[2].colour`. So a file from a newer version, or with an implementation's own
   extra keys, still loads. A `format` above the implementation's is refused.
5. A value of the wrong type, `channels` with `channel_mode` `all`, and anything that breaks the
   rules of sections 2.2 and 5.1 (25 tallies at most, unique names) refuse the whole file, and the
   reply lists every problem. An empty `channels` sets `channel_mode` to `all`, as
   `channels clear` does.
6. Channels the server doesn't have are left out of `channels` and `dossier_channels`, `exclusions`
   entries for roles it doesn't have are left out, `dossier_examples` and `dossier_reactions`
   entries for interests the server won't have after the import are left out, and a `tracking_sticker` that isn't one of the server's stickers
   becomes none; the reply says so. If that empties the channel list,
   `channel_mode` becomes `all`.

The settings and the tallies are saved together, in one change.

### 2.4 Exclusions

Mods can leave people out of some of the bot's features. The author of a
message is **excluded from** a feature when an `exclusions` entry for their user ID, or for one of
the roles they have in the server, has that feature. Excluded from:

- `redaction`: their messages are never redacted, randomly or not (section 4.1, item 9);
- `tallies`: their messages don't count and get no tally reaction (section 5.3), and tally
  leaderboards leave them out (section 5.4);
- `embeds`: their messages get no embed fix of any kind: no reply, no replacement, no sticker, no
  upload (section 8.3);
- `reactions`: their messages get no reactions to people (section 9.2), whatever the rules say;
- `dossiers`: they can't enlist, and if they did, their messages aren't recorded and
  their file can't be viewed (section 10). Their file is kept, and still loses its old days.

An exclusion changes nothing else: the person's counts and reaction rules are kept, and they can
use every command as before.

### 2.5 Data files

A settings file leaves out the pause and everything the bot records. To move a
server to a bot account run by someone else, `/cia-admin export data:true` (section 6.1) also sends
a **data file**: a UTF-8 JSON object of at most 8 MiB. Its keys:

| Key | JSON type | Holds |
|---|---|---|
| `ciabot_data` | number | `1`. Required. |
| `pause` | `null`, `"forever"` or number | The pause: none, until resumed (`paused_forever`), or `paused_until` in Unix seconds. |
| `tallies` | array of objects | Each with `name` (string, a tally name as in section 5.1) and `counts`: an array of objects with `user` (a user ID as a decimal string), `count` (an integer, at least 1) and `last` (the time of their last counted message, section 5.3, in Unix seconds). |
| `dossiers` | array of objects | Each with `user` (a user ID as a decimal string), `enlisted` (when they enlisted, in Unix seconds) and `days`: an array of objects with `day` (an integer, section 10.2) and `totals`. |
| `raads` | array of objects | Each with `user` (a user ID as a decimal string) and `score` (an integer from 0 through 240): the member's saved RAADS-R score (section 12). |

A day's `totals` is an object with `messages`, `scored` and `redactions` (integers, at least 0),
`hours` (24 integers, at least 0, hour 0 first), and `interests`, `channels` and `replies` (objects
mapping an interest, or a channel or user ID as a decimal string, to an integer, at least 1), as
section 10.2 counts them. Keys left out are zero or empty. Times are numbers and MAY have fractions;
an implementation MAY keep them to the whole second, rounding down.

**Exporting** writes `ciabot_data`, `pause` (`null` when not paused), `tallies` with every
tally of the server and all its counts, `raads` with every RAADS-R score saved in the server, and
`dossiers`: every person enlisted in the server, with or without recorded days, and their days in
the window. An implementation without dossiers (section 10) or RAADS-R (section 12) leaves that key
out. Nothing else is written: no webhooks, and nothing an implementation only keeps in memory.

Everything a feature saves for a server MUST be something the data file can carry, so a server can
always be moved whole. No feature may keep its records out of an export: a new feature that saves
anything for a server adds a key here in the same PR.

**Importing** applies a data file to the server's latest saved state:

1. `pause`, when it's there, replaces the pause.
2. Each tally in `tallies` that the server has gets exactly the file's counts: the server's own
   counts for that tally are replaced, so importing a file twice changes nothing the second time. A
   tally the server doesn't have is skipped and listed in the reply (import the settings file
   first). Tallies not in the file keep their counts.
3. Each person in `dossiers` is enlisted with the file's `enlisted` time and gets exactly the file's
   days; days before the window are dropped. People not in it keep their files, and without
   `dossiers` no file changes. An implementation without dossiers (section 10) ignores the key and
   lists it.
4. Each person in `raads` gets exactly the file's score. People not in it keep theirs, and without
   `raads` no score changes. An implementation without RAADS-R scores (section 12) ignores the key
   and lists it.
5. Keys the implementation doesn't know, at any level, are ignored and listed by their path, like
   `tallies[0].colour`. A `ciabot_data` above the implementation's is refused.
6. A missing key in an object of `tallies`, `counts`, `dossiers`, `days` or `raads` (all their keys
   are required), a value of the wrong type or range, a tally listed twice, a user counted twice in
   one tally, a person with two dossiers, a day listed twice in one dossier, or a person with two
   scores refuses the whole file, and the reply lists every problem.

Everything the file changes is saved together, in one change.

## 3. Matching

Trigger words and tally words use the same matcher. Given a list of terms and a message text, it
returns the occurrences in order.

### 3.1 Terms

- Each term has text and a mode: `word` (the default when unset) or `substring`. Mode names are
  parsed case-insensitively with surrounding whitespace ignored; anything else is an error.
- Term text is trimmed, lower-cased (section 3.3) and every internal run of whitespace becomes one
  space. A term that is empty after trimming never matches.
- A space in a normalized term matches **one or more** whitespace runes in the text. So the term
  `dirty bomb` matches `dirty bomb`, `dirty  bomb` and `dirty\n\tbomb`, but not `dirty old bomb` or
  `dirtybomb`.
- Whitespace is Unicode whitespace: tab, LF, VT, FF, CR, space, U+0085, U+00A0 and every rune in
  categories Zs, Zl and Zp. U+200B (zero-width space) is **not** whitespace.

### 3.2 Word mode and boundaries

A **word rune** is `_`, any letter (category L), any decimal digit (Nd) or any non-spacing mark
(Mn). Everything else (punctuation, symbols, whitespace, emoji, masked text) is a non-word rune.

In `word` mode a term needs a boundary only at an edge that is itself a word rune:

- if the term's first rune is a word rune, the rune before the match MUST NOT be a word rune (or
  the match is at the start of the text);
- if the term's last rune is a word rune, the rune after the match MUST NOT be a word rune (or the
  match is at the end of the text).

An edge that is punctuation needs no boundary.

| Term | Text | Matches |
|---|---|---|
| `bomb` | `bomb! (bomb), "bomb"... bomb's` | four times |
| `bomb` | `bombastic`, `atombomb`, `bomb_squad`, `bomb2`, `bombé` | no |
| `.net` | `asp.net and .NET` | `.net`, `.NET` |
| `.net` | `.network` | no (the `t` edge needs a boundary) |
| `js` | `nodejs js` | only the second `js` |

`substring` mode has no boundary checks: `js` matches `JS`, `nodejs` and `.jsx`.

### 3.3 Case folding

Matching is case-insensitive using Unicode **simple** lowercase mapping, one rune to one rune,
applied to both term and text (`ÜBER` matches `über`). No full case folding (`ß` does not match
`ss`) and no Unicode normalization (precomposed and decomposed forms are different text).

### 3.4 Scanning: leftmost, longest, no overlaps

Scan the text rune by rune from the start. At each position, try every term; if any matches, take
the one whose match ends furthest (ties: the term listed first), record it and continue scanning
right after it. If none matches, move one rune forward. Consequences:

- the leftmost match wins, then the longest at that position: with terms `dirty` and `dirty bomb`,
  `dirty bomb` yields one match `dirty bomb`;
- matches never overlap: substring term `aa` in `aaaaa` matches twice.

Each match reports the term and the exact span of the original text (original casing and original
whitespace).

### 3.5 Masked syntax

Before scanning, these regions of the text are **masked**: they never match, a match can't start,
end or run inside them, and each masked rune counts as a non-word, non-whitespace rune (so a masked
region ends a word, and a phrase never spans one). Regions are found on the original text; their
union is masked.

| Region | Rule |
|---|---|
| Code block | A run of 3 or more backticks opens; the next ` ``` ` after the whole opening run closes. Delimiters included. |
| Inline code | A run of 1 or 2 backticks opens; the next occurrence of that same string (`` ` `` or ` `` `) closes. Delimiters included. |
| URL | `http://` or `https://` (case-insensitive), not preceded by an ASCII letter, digit or `_`, plus every following non-whitespace character (at least one). |
| User and role mentions | `<@ID>`, `<@!ID>`, `<@&ID>` (ID = ASCII digits) |
| Channel mentions | `<#ID>` |
| Slash command mentions | `</NAME:ID>`, NAME = one or more characters other than `<`, `>` and newline |
| Timestamps | `<t:N>` or `<t:N:S>`, N = optional `-` then digits, S = one ASCII letter |
| Custom emoji | `<:NAME:ID>` or `<a:NAME:ID>`, NAME = word characters (`[A-Za-z0-9_]`) |
| Mass mentions | `@everyone`, `@here`, followed by a non-word character or end of text |

Code spans are found left to right: at a backtick run, if its closing delimiter exists, the whole
span is code and scanning resumes after it; if not, the run is plain text (Discord shows it
literally) and scanning resumes after the run. So `` `bomb `` and ` ```bomb ` both match `bomb`.

A term that itself contains masked syntax (for example `` `bomb` `` or a URL) never matches.
Unicode emoji are not masked.

Examples: `` `x`bomb `` matches `bomb` (the code span ends the word); `dirty `x` bomb`,
`dirty <@1> bomb` and `dirty https://x.test bomb` do not match `dirty bomb`.

### 3.6 URL detection for tallies

Separately from masking, "the message contains a URL" means the URL rule in 3.5 matches anywhere in
the raw text, **inside code too**. Used by tallies with the skip-URLs flag (section 5). Shared cases:
[`cases/url.json`](cases/url.json).

## 4. Redaction ("the cover-up")

### 4.1 Which messages are considered

A message is never redacted when any of these hold:

1. the author is a bot or the message came from a webhook (this includes the bot's own replays);
2. the message is not a regular message or a reply: system messages (joins, pins, boosts, ...)
   and forwarded messages are left alone;
3. the bypass prefix is non-empty and the message content starts with it. Such a message is left
   alone entirely: it isn't counted for tallies, gets no tally reaction, no embed fix and no
   reaction to its author either;
4. the message has attachments, stickers or a poll (deleting it would lose them);
5. the server has `enabled` off, or redaction is paused (section 2.2);
6. `channel_mode` is `allow` and the channel is not in `channels`, or `channel_mode` is `deny` and
   the channel is in `channels`. A thread counts as listed when the thread itself or its parent
   channel is listed. With `channels_cover` `everything`, such a message is left
   alone entirely, like item 3, whatever `enabled` and the pause say;
7. the message is the opening message of a post in a forum or media channel (deleting it would
   leave the post without its opening message);
8. the message is not in a server (DMs);
9. the author is excluded from `redaction` (section 2.4).

Text inside masked syntax (section 3.5) is never matched, so it is never redacted. Edited
messages are not looked at again.

These skips apply to redaction only, except items 3 and, with `channels_cover` `everything`, 6.
Tallies have their own rules (section 5).

### 4.2 Chances

Find the trigger words' occurrences (section 3). Occurrence `n` (0-based, in message order) is
redacted with chance, in percent:

```
chance(n) = clamp(min(base_chance + n × escalation, max_chance), 0, 100)
```

With defaults, a message with 3 occurrences rolls 20%, 35%, 50%; from the 6th occurrence on, 90%.
Not every occurrence is redacted, and zero redactions is a normal outcome. A message without any
occurrence can still be redacted at random (section 4.6).

### 4.3 Draw order

For each occurrence in order:

1. draw `roll = IntN(100)`; the occurrence is redacted when `roll < chance(n)`;
2. only if redacted, draw `IntN(len(styles))` to pick its style.

No other draws happen. With no occurrences, these draws don't happen, and section 4.6 decides
whether the message is redacted at random; with `random_chance` 0 it isn't, and the random source
is not used at all. Shared cases fix the draws; see [`spec/cases/README.md`](cases/README.md).

### 4.4 Building the censored text

Each redacted occurrence is replaced, in place, by its style wrapped in backticks; all other text is
kept byte for byte.

- **Style cleanup.** Backticks are removed from the style and the result trimmed; if nothing is
  left, `[REDACTED]` is used. (Stored styles can't contain backticks, so this only matters for
  callers that bypass validation.) An empty style list means the default list.
- **Zero-width space.** To keep code spans from merging, a U+200B ZERO WIDTH SPACE is inserted:
  - before the opening backtick, if the output so far ends with a backtick (text before the match,
    or the previous replacement when two are adjacent);
  - after the closing backtick, if the original text right after the match is a backtick.
- If nothing was redacted, the text is unchanged and the message is left alone.

Example: `bomb` and `bomb` both redacted with style `[CLASSIFIED]` in `a bomb bomb` gives
``a `[CLASSIFIED]` `[CLASSIFIED]` ``.

**Default styles**, in this order:

```
[REDACTED]
[REDACTED BY CIA]
[REDACTED BY FBI]
[REDACTED BY NSA]
[REDACTED BY MI6]
[REDACTED BY KGB]
[EXPUNGED]
[CLASSIFIED]
[DATA EXPUNGED]
[MESSAGE SCRUBBED BY THE CCP]
[BLOCKED BY CIA]
[REMOVED FOR NATIONAL SECURITY]
[THIS WORD DOES NOT EXIST]
████████
********
```

### 4.5 Replay and delete

When at least one occurrence was redacted, the bot replaces the message:

1. Post the replay in the same channel through the channel's webhook, under the author's server
   nickname (falling back to their display name, then their username, made into a webhook name as
   below) and their server avatar (falling back to their user avatar, then Discord's default
   avatar). For a
   message in a thread, the replay goes into the same thread through the parent channel's
   webhook.
2. Then delete the original message.

The replay goes out first so that a message is never deleted without its replacement. If the
replay fails, the original is left alone. If deleting the original fails, the bot deletes the
replay again, so the channel ends up as it was.

When Discord's answer never comes (a timeout, a lost connection, a server error), the request may
have worked all the same, or may still be carried out a little later. A replay without an answer
SHOULD NOT be posted again, with this text or another. After a delete without an answer, the bot SHOULD
keep the replay, or delete it only once it has waited some seconds and then found the original still
there. When it can't tell, both messages should stay: a message shown twice is better than one that's lost.
Waiting makes a loss unlikely, not impossible, since a delete can land after that look; only keeping the
replay rules it out. A request that was never sent, for example because of a rate limit, counts as
refused.

**Webhook name.** Discord refuses a webhook message whose username contains `discord` or `clyde` in
any case, so both words are removed from the author's name, whatever their case, again and again until
neither is left (removing one can form another: `disdiscordcord`). Case folding counts here, so `ſ`
(U+017F) reads as `s`, and `İ` and `ı` read as `i`. Surrounding whitespace is then trimmed and the
name cut to 80 characters. If nothing visible is left, the name is `Citizen`.

**Replay text.** The censored text (section 4.4). If the original was a reply, the replay starts
with a quote line linking the replied-to message, because webhook messages can't be replies:

```
> ↪ Replying to <@AUTHOR_ID>: https://discord.com/channels/GUILD_ID/CHANNEL_ID/MESSAGE_ID
censored text
```

`AUTHOR_ID` is the replied-to message's author. When that author is unknown or the replied-to
message came from a webhook (a webhook isn't a user), the line is
`> ↪ Replying to https://discord.com/channels/GUILD_ID/CHANNEL_ID/MESSAGE_ID`. One line feed
(U+000A) separates the quote line from the censored text. If the replay text is longer than 2000
characters (Unicode code points), the message is left alone. Shared cases:
[`spec/cases/replay.json`](cases/replay.json).

The replay MUST disable all mentions (no user, role, `@everyone`/`@here` pings, including the
author mention in the quote line), whatever the text contains.

**Webhooks.** One webhook per channel (a thread uses its parent's), named `CIABot`, created on
first use and reused. The bot caches each channel's webhook (ID and token). When nothing is
cached, it reuses a webhook of its own named `CIABot` in that channel if there is one, else it
creates one. A webhook that someone else made is never its own, whatever its name. If Discord reports
the cached webhook gone, the bot forgets it, sets up another and retries the replay once. It does the
same when Discord refuses the replay because the webhook was moved to a forum or media channel, and
when the replay came out in another channel, because the webhook was moved there, once it has
deleted that replay; if it can't, it posts nothing more and leaves the original alone. The webhook token is a secret and MUST NOT be logged.

**Permissions.** If the bot lacks Manage Messages or Manage Webhooks in the channel (a thread's
parent for threads), it leaves the message alone and logs which permission is missing. Errors
never reach the channel.

### 4.6 Random redaction


So that no message is ever quite safe, a considered message (section 4.1) with no trigger
occurrence at all can be redacted anyway. A message with occurrences never is, even when none of
them was redacted. Chances are in hundredths of a percent:

1. If `random_chance` is 0, stop: the message is left alone, and nothing is drawn.
2. Draw `roll = IntN(10000)`. Unless `roll < random_chance`, stop.
3. Find the message's **words**: the maximal runs of runes that are neither whitespace (section
   3.1) nor masked (section 3.5). So punctuation stays with its word (`bomb!` is one word), and
   code, links, mentions, timestamps and custom emoji are never redacted. With no words, stop.
4. For each word in order, draw `IntN(10000)`; the word is picked when the draw is below
   `random_word_chance`.
5. If no word was picked, draw `IntN(len(words))` and pick that word.
6. For each picked word in order, draw `IntN(len(styles))` for its style.

The picked words are replaced as in section 4.4, and the message is replayed as in section 4.5.
A server whose settings were stored before random redaction existed MAY keep `random_chance` 0 until
it is set.
With the defaults for new servers, 1 message in 200 without trigger words is picked, and then about 1 word in 12
is redacted, at least one. Shared cases: [`cases/random_redact.json`](cases/random_redact.json).

**Key words.** With `random_mode` `keywords`, a topic model that is ready (section
11.1) and at least one candidate word in the message (section 11.3), steps 3 to 6 are replaced by:

1. Rank the candidate words (section 11.3). The first is picked.
2. For each next candidate in rank order, draw `IntN(10000)`; the candidate is picked when the draw
   is below `random_word_chance`.
3. Every span of every picked candidate is redacted. For each span in message order, draw
   `IntN(len(styles))` for its style.

So a message loses its key word everywhere it appears, and with the defaults about 1 in 12 of its
other candidates. Spans leave out the punctuation around a word, so `bomb!` becomes
`` `[REDACTED]`! ``. A message without candidate words, or any message while the model isn't ready,
goes through steps 3 to 6. Shared cases: the `keyword_redact` section of
[`cases/topics.json`](cases/topics.json).

## 5. Tallies and leaderboards

### 5.1 Tallies

A tally is a named counter in one server:

| Field | Rules |
|---|---|
| name | 1–32 chars of `a-z`, `0-9`, `-`, `_`. Unique per server; can't be renamed. |
| words | 0–50 terms, same rules and match modes as trigger words. A tally needs at least one word or a topic. |
| reaction | Not blank, at most 100 runes. One unicode emoji, one custom server emoji, or a short word spelled in regional-indicator letters (e.g. 🇧🇦🇩, added as one reaction per letter, in order). See 5.5. |
| header | At most 200 runes, surrounding whitespace trimmed; shown above the leaderboard as written (Markdown and custom emoji work, nobody is pinged). Empty by default. |
| cooldown | Whole seconds, 0 (off, the default) to 7 days. |
| skip URLs | Messages containing a URL (section 3.6) don't count. |
| topic | 0–20 examples, each 1–100 runes, not blank, no leading or trailing whitespace, no exact duplicates. Messages close to one of them count (section 5.3). None by default. |
| topic threshold | Whole percent, 1–100, default 35. How close a message must be to the topic to count. |

A server has at most 25 tallies. Deleting a tally deletes its counts. Resetting clears the counts
and keeps the configuration.

### 5.2 Default tally: `js`

Every new server gets one tally, on purpose:

| Field | Value |
|---|---|
| name | `js` |
| words | `js` in **substring** mode |
| reaction | 🇧🇦🇩 |
| header | `Biggest JS enjoyers` |
| skip URLs | yes |

This is the community's "js bad" running joke: any mention of JS, even inside another word
(`nodejs`, `.jsx`), gets BAD. Substring mode is deliberate; implementations MUST NOT "fix" it to word mode.
Messages with a URL are skipped so links to `.js` files don't count.

### 5.3 Counting

For each message and each tally the message **counts for**: the tally's words match the message
(section 3), or the tally has a topic and the message's score for it (section 11.2)
is at least the tally's topic threshold, as a percentage (`score × 100 ≥ threshold`). Topics are
scored only for tallies whose words don't match and that don't skip the message for its URL, all
at once; while the topic model isn't ready (section 11.1), or for a message too short to score,
tallies count by their words only. An implementation MAY give up on a message the model hasn't scored
after 3 seconds or more, and count it by words only; it then logs that.

1. If the tally skips URLs and the message contains one, do nothing for that tally.
2. Add 1 to the author's count for that tally: **once per message**, however many times its words
   appear. The time of a message is its Discord timestamp.
3. With a cooldown, a message less than `cooldown` seconds after the author's last *counted*
   message for that tally is not counted (the last-counted time doesn't move).
4. React with the tally's reaction, whether or not the cooldown let the message count. If the
   cover-up replaced the message (section 4.5), the reaction goes on the replay, since the original
   is gone; the count still goes to the original author. The letters of a spelled word are added
   in order; if one fails, the rest of that word is skipped.

Words are matched against the message text as sent, with the matcher of section 3 (so text in code,
mentions and URLs never matches). Tallies are independent of redaction: the pause, `enabled`, the
channel lists and attachments stop redaction, not tallies. Messages the pipeline doesn't look at
(section 4.1, items 1, 2, 3 and 8: bots, webhooks including the bot's own replays, system messages,
forwards, the bypass prefix, DMs) are not counted, and neither is any message while
`tallies_enabled` is off or, with `channels_cover` `everything`, outside the channel list (item 6).
Nor is a message whose author is excluded from `tallies` (section 2.4), and it gets no tally
reaction. Edited messages are not looked at again. A failure to count or react is logged and never
shown in the channel. Shared cases:
[`cases/tally.json`](cases/tally.json), and for topics the `counting` section of
[`cases/topics.json`](cases/topics.json).

### 5.4 Leaderboard

The leaderboard of a tally is its top 10 users by count (users with count 0 are not listed), under
the tally's header, or `<name> leaderboard` when the header is empty. Ties go to the user whose last
counted message is earlier, then to the lower user ID. Users excluded from `tallies` (section 2.4) are left out and the next ones move up; their counts are kept. Finding who has an
excluded role may need a lookup per user: an implementation MAY look at only the 20 users after the
top 10 (not counting users excluded by their own entry), showing fewer than 10 when more are left
out. A user who left the server has no roles. Users are shown as mentions (so their names
show), but the leaderboard MUST NOT ping them. With no counts yet it says so. Unlike other command
replies, the leaderboard is visible to the whole channel.

### 5.5 Reactions

A reaction value is read with surrounding whitespace trimmed, as one of:

- **Custom emoji**: `<:name:id>` or, animated, `<a:name:id>` (name 2-32 of `A-Z`, `a-z`, `0-9`,
  `_`; id 1-20 digits). One reaction.
- **Spelled word**: only regional-indicator letters (U+1F1E6 to U+1F1FF), 1 to 10 of them, each
  letter at most once (Discord can't add the same reaction twice). One reaction per letter, in
  order. A pair of these letters also reads as a flag (🇧🇦), which is why they are
  added one by one.
- **Unicode emoji**: anything else that has at least one non-ASCII rune, and no whitespace, no
  regional-indicator letters (a word is spelled in nothing but those), no ASCII letters and no
  ASCII punctuation other than `#` and `*` (digits, `#` and `*` appear in
  keycap emoji). One reaction. This check is loose on purpose; Discord has the final say when the
  bot reacts.

Anything else is refused. Shared cases: the `reactions` section of
[`cases/tally.json`](cases/tally.json).

## 6. Commands

All commands are slash commands, usable in servers only (not in DMs), but for one message command
(section 6.3). **Mods** are members with
Discord's Manage Messages permission: mod commands set `default_member_permissions` to Manage
Messages, so server admins can re-assign them per role in Server Settings → Integrations. Discord
applies permissions per top-level command, so commands for anyone and mod commands are separate
top-level commands: `/cia` for anyone and `/cia-admin` for mods, each with subcommands. Mods manage
tallies with `/cia-admin tally …` and anyone can see a tally's leaderboard with `/cia leaderboard`.
These used to be the top-level commands `/tally` and `/leaderboard`.
`/cia` and `/cia-admin` are the defaults. With `CIABOT_COMMAND_NAME` (section 2.1)
the bot uses `/<name>` and `/<name>-admin` everywhere
this document says `/cia` and `/cia-admin`, including where a reply or help text names a command.
Registering the commands replaces the ones registered before, so a renamed command doesn't linger
under its old name. Replies are ephemeral unless noted, never ping anyone, and on failure show a
short friendly message (details go to the log, never to the user).

| Command | Who | Status | Does |
|---|---|---|---|
| `/cia status` | anyone | built | Shows redaction state (`off`, `paused until resumed`, `paused until <time>`, or `watching`; `off` wins over paused), chances (with the random chances), number of trigger words, styles and tallies, and the bypass prefix (or `off`), and the number of embed-fix rules with whether embed fixes are on (and whether tallies and reactions are on), and whether dossiers are on with how many people enlisted, and the topic model's state (section 11.1) when the implementation has a model or `random_mode` is `keywords`. |
| `/cia-admin pause duration:` | mods | built | Pause redaction for a duration, or `forever`. |
| `/cia-admin resume` | mods | built | End a pause. |
| `/cia-admin export [data:]` | mods | built | Send the server's settings and tallies as a settings file (section 2.3), and with `data` its data file (section 2.5). |
| `/cia-admin import file:` | mods | built | Load a settings file or a data file, after showing what would change. |
| `/cia-admin words add\|remove\|list` | mods | built | Edit trigger words (optional match mode on add). |
| `/cia-admin words add-bulk words: [match:]` | mods | built | Add many trigger words at once, comma-separated. |
| `/cia-admin styles add\|remove\|list` | mods | built | Edit redaction styles. |
| `/cia-admin set` | mods | built | Set chances, bypass prefix, enabled, embeds, embeds mode, the random chances, tallies and reactions, dossiers and the random mode. |
| `/cia-admin channels allow\|deny\|clear\|list` | mods | built | Edit the channel allow or deny list. |
| `/cia-admin channels scope covers:` | mods | built | Choose whether the channel list covers redaction only or everything. |
| `/cia-admin embeds add\|remove\|list` | mods | built | Edit the embed-fix rules (section 8). |
| `/cia-admin embeds sticker [sticker:] [chance:] [cooldown:]` | mods | built | Pick the sticker for links with tracking junk (section 8.6), how often it's sent, or turn it off. |
| `/cia-admin reactions add\|remove\|list` | mods | built | Edit the reaction rules (section 9). |
| `/cia-admin exclude add\|remove\|list` | mods | built | Leave users and roles out of features (section 2.4). |
| `/cia-admin dossiers add-interest\|remove-interest\|examples\|reaction\|interests` | mods | built | Edit the server's own dossier interests and their examples (section 10.3), and interests' reactions (section 10.5); `interests` lists them all. |
| `/cia-admin dossiers add-channel\|remove-channel\|channels` | mods | built | Choose the channels dossiers record in (section 10.2). |
| `/cia-admin tally create name: reaction: [words:] [match:] [topic:] [threshold:]` | mods | built | Create a tally; `words` comma-separated; `match:substring` opt-in. With `topic:` (and `[threshold:]`), `words` is optional. |
| `/cia-admin tally topic tally: [examples:] [threshold:]` | mods | built | Give a tally a topic, change it or its threshold, or remove it. |
| `/cia-admin tally test text:` | mods | built | Show a message's key words and how it scores on each tally's topic. |
| `/cia-admin tally words-add\|words-remove` | mods | built | Edit a tally's words. |
| `/cia-admin tally reaction` | mods | built | Change the reaction. |
| `/cia-admin tally header [text:]` | mods | built | Change the leaderboard header; no text clears it. |
| `/cia-admin tally cooldown duration:` | mods | built | Set the per-user cooldown, or `off`. |
| `/cia-admin tally skip-urls enabled:` | mods | built | Choose whether messages with a URL count. |
| `/cia-admin tally delete` | mods | built | Delete the tally and its counts. |
| `/cia-admin tally reset` | mods | built | Clear counts, keep configuration. |
| `/cia-admin tally list` | mods | built | List the server's tallies. |
| `/cia leaderboard tally:` | anyone | built | Show the leaderboard (section 5.4), visible to the channel. |
| `/cia raads set score:` | anyone | built | Save or replace your RAADS-R total in this server (section 12). |
| `/cia raads view` | anyone | built | Show your current score privately (section 12). |
| `/cia raads forget` | anyone | built | Delete your score in this server (section 12). |
| `/cia raads take` | anyone | built | Link to a page where you can take the RAADS-R (section 12). |
| `/cia raads leaderboard` | anyone | built | Show this server's RAADS-R leaderboard privately (section 12.1). |
| `/cia-admin sync push` | mods | built | Make every synced bot exactly like this one (section 13.5). |
| `/cia-admin emoji import message: [name:]` | mods | planned (#268) | Add a linked message's custom emojis and stickers to the server (section 6.3). |
| **Import emojis and stickers** (message command) | mods | planned (#268) | The same for the message it's used on (section 6.3). |
| `/cia dossier enlist\|forget` | anyone | built | Open or delete your own file (section 10.1). |
| `/cia dossier view [agent:] [share:]` | anyone | built | Show your file or someone's (section 10.4), visible to the channel with `share:true`. |

Tally name options autocomplete from the server's tallies. Settings changes follow the rules in
section 2.2 and section 5.1; a rejected change says what was wrong in plain words.

### 6.1 Settings commands

Every `/cia-admin` change applies to the server's latest saved settings and is checked against
section 2.2 as a whole; if any rule fails, nothing is saved and the reply lists each problem.

- **`pause duration:`** `forever` (any case), or whole numbers with units `s`, `m`, `h`, `d` (24
  hours) or `w` (7 days), optionally combined and spaced: `30m`, `1h30m`, `2d 12h`. Case and
  surrounding spaces are ignored. The total MUST be more than zero and at most 100 years (longer:
  use `forever`). A duration sets `paused_until` to now plus the duration and clears
  `paused_forever`; `forever` sets `paused_forever` and clears `paused_until`. The reply shows when
  the pause ends.
- **`resume`** clears `paused_until` and `paused_forever`. Resuming when not paused is not an error.
- **`words add text: [match:]`** trims the text and collapses inner whitespace to single spaces.
  `match` is `word` (default) or `substring`. A word already listed (case-insensitive) is refused.
  **`words remove text:`** removes the listed word equal to the text, compared the same way.
- **`words add-bulk words: [match:]`** takes up to 6000 characters (Discord's limit
  for a text option): words or phrases separated by commas, each read like `words add`'s text,
  empty entries dropped, all with the `match` mode. In order, each word is skipped if it's over 100
  runes, repeats an earlier entry of the list, or is already listed (compared as for `words add`);
  otherwise it is added, unless the list is full (`words` at its limit), in which case it is cut
  off. Whole words only: nothing is cut in the middle. All the additions are one change. The reply
  says how many words were added (with the match mode) and how many the list now has, the last
  word added, how many were cut off and why, and how many were skipped for each reason.
- **`styles add text:` / `styles remove text:`** trim the text; styles compare exactly. Removing the
  last style is refused.
- **`set`** takes any of `base_chance`, `escalation`, `max_chance` (0–100), `bypass_prefix`,
  `enabled`, `embeds` (sets `embeds_enabled`) and `embeds_mode` (`reply` or
  `replace`), and `random_chance` and `random_word_chance` (percentages from 0 to 100
  with up to two decimals, like `0.5`, stored in hundredths of a percent), `tallies` (sets
  `tallies_enabled`) and `reactions` (sets `reactions_enabled`), `dossiers` (sets `dossiers_enabled`), and `random_mode` (`words` or
  `keywords`); at least one is required. Setting `random_mode` to `keywords` while the
  topic model isn't ready is allowed, and the reply says that random words are picked until it is.
  `bypass_prefix:off` (any case) turns the bypass off. The reply lists each old and new value.
- **`channels allow channel:` / `channels deny channel:`** add the channel to the list and set
  `channel_mode` to `allow` or `deny`. Adding to the other mode while the list is non-empty is
  refused (clear the list first), as is adding a listed channel. Threads can't be picked.
  **`channels clear [channel:]`** removes that channel, or empties the list when no channel is
  given; an empty list sets `channel_mode` back to `all`. **`channels list`** shows the mode and the
  channels. **`channels scope covers:`** sets `channels_cover` to `redaction` or
  `everything`, and the reply says where the bot now works.
- **`embeds add site: host: [keep_query:] [upload:]`** reads `site` and `host` as in section
  8.4; `keep_query` defaults to `false`. `upload` left out keeps the site's current value, or
  `false` for a new site. If the site already has a rule, the new one replaces it
  and the reply shows the old and new rule; otherwise it is added. **`embeds remove site:`** removes
  the site's rule (`site` read the same way); a site without one is refused. **`embeds list`** shows
  the rules in order.
- **`reactions add user: reaction: [chance:]`** reads the reaction as in section 5.5;
  `chance` is a whole percentage from 1 to 100, default 100. If the user already has a rule with
  that reaction, its chance is replaced and the reply shows the old and new chance; otherwise the
  rule is added at the end. **`reactions remove user: [reaction:]`** removes the user's rule with
  that reaction, or all of the user's rules when no reaction is given; a user without such a rule
  is refused. **`reactions list`** shows the rules in order. Users are shown as mentions, never
  pinged.
- **`embeds sticker [sticker:] [chance:] [cooldown:]`** sets
  `tracking_sticker` to one of the server's stickers, given by ID or by name (case-insensitive), and
  offers them as autocomplete. A sticker the server doesn't have is refused. `chance` (1–100) sets
  `tracking_sticker_chance`; `cooldown` sets `tracking_sticker_cooldown`, read like a tally's
  cooldown (section 6.2). Options left out keep their values; with no options at all, the sticker
  is turned off (`tracking_sticker` none, the chance and cooldown kept). The reply shows the
  sticker, its chance and its cooldown.
- **`exclude add who: [features:]`** `who` is a user or a role (a mentionable
  option); the server's @everyone role is refused. `features` is `redaction`, `tallies`, `embeds`,
  `reactions`, `dossiers` or `everything` (default). It adds those features to the user's or role's entry, or
  adds an entry at the end; when the entry already has all of them, it is refused.
  **`exclude remove who: [features:]`** takes those features (default: all) off the entry, and
  removes the entry when none are left; a user or role without the feature, or without an entry,
  is refused. **`exclude list`** shows the entries in order, users and roles as mentions (never
  pinging), each with its features, or `everything` when it has all of them. Replies say what the
  user or role is now left out of.
- **`dossiers add-interest text: [examples:]`** adds an interest to
  `dossier_interests`, surrounding whitespace trimmed; one already there or built in (compared
  case-insensitively) is refused. With `examples`, its `dossier_examples` entry gets them: examples
  separated by commas, each trimmed with inner whitespace collapsed, empty ones and repeats
  dropped, at least one left. **`dossiers remove-interest text:`** removes one, compared
  case-insensitively, with its examples and its reaction, and offers them as autocomplete; a
  built-in interest, or one the server doesn't have, is refused. **`dossiers examples interest:
  [examples:]`** replaces the examples of one of the server's own interests, read as for
  `add-interest`; without `examples`, it removes them, so the interest is its own example again.
  A built-in interest, or one the server doesn't have, is refused. **`dossiers reaction interest:
  [reaction:]`** sets the reaction (section 5.5) of any of the server's interests, built in or
  its own, or without `reaction` removes it; an interest the server doesn't have, or removing a
  reaction that isn't set, is refused. **`dossiers interests`** lists the built-in interests and
  the server's own, with the server's examples and every reaction.
- **`dossiers add-channel channel:`** adds a channel to `dossier_channels`, and
  **`dossiers remove-channel channel:`** removes one; adding one already listed, or removing one
  that isn't, is refused. **`dossiers channels`** lists them, or says that dossiers record in
  every channel when there are none. Replies say where dossiers now record.
- **`export [data:]`** replies with the server's settings file (section
  2.3) attached. It MAY be named `<command name>-settings.toml`, like `cia-settings.toml`. With
  `data:true` the server's data file (section 2.5) is attached too, with everything section 2.5
  says an export writes; there is no option to leave anything out. It MAY be named `<command
  name>-data.json`. The reply then says to import the settings file first and the data file after,
  and, from an implementation with dossiers or RAADS-R, that the file holds people's activity and
  scores, to be given only to whoever runs the bot for the server. A data file over 8 MiB is
  refused.
- **`import file:`** reads the attached file as section 2.3 says, or, when its first
  character after an optional byte order mark and whitespace is `{`, as a data file
  (section 2.5). Both kinds then work the same way. A file that can't
  be read, or that breaks a rule, is refused with every problem listed; nothing is saved. Otherwise
  the reply lists each change it would make (deleted tallies included), the keys it ignores and
  what it leaves out, with a button to confirm and one to cancel, and nothing is saved yet. On
  confirm, the file is applied again to the latest saved settings (which may have changed since)
  and saved, and the reply lists the changes made. The buttons MAY expire. A file that changes
  nothing says so, with no buttons.
- Lists too long for one message (2000 characters) are sent as an attached text file.

### 6.2 Tally commands

Every `/cia-admin tally` change applies to the tally's latest saved state and is checked against
section 5.1 as a whole; if any rule fails, nothing is saved and the reply lists each problem.

- Tally names typed in options are read with surrounding whitespace trimmed and lower-cased. A name
  that doesn't exist is refused (it doesn't create one).
- **`create name: reaction: [words:] [match:] [topic:] [threshold:]`** `words` is comma-separated; each word is trimmed with
  inner whitespace collapsed, and empty entries are dropped. All words get the `match` mode: `word`
  (default) or `substring`. The reaction follows section 5.5. Creating a tally whose name exists, or
  a 26th tally, is refused. New tallies have no header, no cooldown and count messages with URLs.
  It also takes `topic:`, the topic's examples, and `threshold:` (1–100,
  default 35), and `words` becomes optional; a tally needs `words`, `topic` or both.
- **Topic examples** are typed comma-separated, like `cat, dog, vet`: each is trimmed
  with inner whitespace collapsed, and empty entries and exact repeats are dropped. A list with no
  example left is refused.
- **`words-add tally: words: [match:]`** adds the words (comma-separated, same rules) with the
  `match` mode. A word already in the tally (case-insensitive) is skipped and named in the reply
  (it used to refuse the command); when every word is, the command is refused.
  **`words-remove tally: words:`** removes them; a word not in the tally is refused, and so is
  removing the last word (delete the tally instead) unless the tally has a topic.
- **`topic tally: [examples:] [threshold:]`** with `examples` replaces the tally's
  topic, and with `threshold` (1–100) its threshold. A threshold alone needs a tally that has a
  topic. With neither option, the topic is removed (the threshold is kept); a tally without words
  can't lose its topic. When the topic model isn't ready, the reply says the tally counts by its
  words only until it is.
- **`test text:`** shows the message's first five key words in rank order (section
  11.3), each as its first span is written, or that it has none, and, for each tally with a topic,
  its score as a whole percent (rounded), whether that counts, and its threshold, highest score
  first. A message too short to score (section 11.2) says so. With no topic model ready, it is
  refused, with the model's state.
- **`reaction tally: reaction:`** sets the reaction (section 5.5).
- **`header tally: [text:]`** sets the header, trimmed; leaving `text` out clears it.
- **`cooldown tally: duration:`** `off` or `0` turns it off; otherwise whole numbers with units as
  for `pause` (section 6.1), at most 7 days (`1w`).
- **`skip-urls tally: enabled:`** sets the skip-URLs flag.
- **`delete tally:`** deletes the tally and its counts; **`reset tally:`** clears its counts and
  keeps its configuration. **`list`** shows each tally with its reaction, words (substring ones
  marked), its topic's examples and threshold and, when set, cooldown and URL
  skipping.

### 6.3 Importing emojis and stickers

**planned (#268)** Mods can add the custom emojis and stickers of a message to the server, wherever they came from:
a message here can show emojis and stickers of other servers. Cases are in
[`spec/cases/planned/expressions.json`](cases/planned/expressions.json).

**The commands.** Both are for mods, set up as in section 6, and their replies are ephemeral.

- **Import emojis and stickers** is a message command (right-click a message, **Apps**), the one
  command that isn't a slash command. Its name doesn't change with `CIABOT_COMMAND_NAME`.
- **`/cia-admin emoji import message: [name:]`** takes a link to a message:
  `https://discord.com/channels/<server>/<channel>/<message>`, on `discord.com` or
  `discordapp.com`, optionally under `ptb.` or `canary.`, with `http`, surrounding whitespace and
  surrounding `<` `>` allowed and nothing else around it. A message in another server, or in a channel
  the mod can't view or read the history of, is refused as not found, as is a message that isn't there.
  When the bot can't read the channel, the reply says so.
- The message command reads the message again, to see its reactions, when the bot can read the
  channel; otherwise it uses the message as Discord gave it.

**What a message offers**, in this order, each emoji or sticker once (by its ID, where it's first
found):

1. the custom emojis in its text, `<:name:id>` and `<a:name:id>` (animated), in the order they're
   written, inside code and spoilers too. The name is 2 to 32 letters, digits and underscores; the
   ID is 15 to 21 digits. Anything else, like `<:a:1>`, is text;
2. the custom emojis it was reacted with, in the order of its reactions. Unicode reactions are
   left out;
3. its stickers.

An emoji or sticker that is already one of the server's own (by ID) is left out, and the reply
says how many were. At most the first 25 are offered; the reply says how many more there were.
A message that offers nothing says so.

**Names.** What's imported keeps its name, unless that's taken: another of the server's emojis has
it (for an emoji) or another of its stickers (for a sticker), compared without case, counting the
others imported with it. A taken name gets the first of `_2`, `_3`, … that isn't, with the name cut to fit 32
characters for an emoji and 30 for a sticker. With `name:`, which works only when the message offers
exactly one, the import gets that name instead, by the same rule. It must be 2 to 32 letters,
digits and underscores for an emoji, and 2 to 30 characters for a sticker, trimmed; otherwise it's
refused.

**Importing.** The bot needs Create Expressions; without it, the command says so and adds nothing.
When a message offers one emoji or sticker, it's imported at once. When it offers more, the reply
lists them for the mod to pick, with Import and Cancel, and nothing is added until Import; it
expires after 10 minutes. Then, for each:

- an emoji's image comes from Discord's CDN, `https://cdn.discordapp.com/emojis/<id>.gif` for an
  animated one and `.png` otherwise. One over 256 KiB is asked for again at 128, 96, 64 and 48
  pixels, and is refused as too big if none fits;
- a sticker is looked up by ID. A Lottie sticker (format 3) is refused: only Discord makes them. Its
  file comes from Discord's CDN, and one over 512 KiB is refused as too big. It keeps its tags,
  and its description when that's 2 to 100 characters.

The reply lists what was added, each emoji shown as itself, and what wasn't with why: already
there, no room left for emojis, animated emojis or stickers, too big, a Lottie sticker, or
refused by Discord. The audit log names the mod who imported it.

## 7. Discord permissions and intents

Bot permissions needed:

| Permission | Why |
|---|---|
| View Channels | see messages |
| Send Messages | command replies and embed-fix replies |
| Send Messages in Threads | embed-fix replies in threads (section 8) |
| Read Message History | act on messages and reply quotes, and catch up on sync messages (section 13) |
| Manage Messages | delete other users' messages |
| Manage Webhooks | create the per-channel webhook for replays |
| Add Reactions | tally reactions |
| Use External Emojis | custom emoji reactions |
| Embed Links | embed-fix replies show a preview (section 8) |
| Attach Files | embed-fix replies carry uploaded videos (section 8.8), and sync messages carry `sync.json` (section 13) |
| Create Expressions | import emojis and stickers (section 6.3) |

Administrator also works but is not needed and not recommended: a leaked token for an Administrator
bot hands over the whole server. Implementations MUST check for the specific permissions rather
than for Administrator.

Gateway intents: `Guilds`, `GuildMessages` and `MessageContent` (privileged; must also be switched
on in the Developer Portal). `GuildMembers` is not needed: the author's nickname and avatar come
with the message. With sync set up (section 13), also `GuildPresences` (privileged), to see which
other bots are online (section 13.6).

## 8. Embed fixes

Some sites' links show little or no preview in Discord. Embed-fixer services serve the same post at
another domain, with a preview Discord can show. Mods list rules in the server's `embed_fixes`
(section 2.2); the bot replies to messages linking to a listed site with the fixed links, and hides
the original message's preview. For sites whose rule says so, it posts the post's video itself
instead (section 8.8). Shared cases: [`cases/embed.json`](cases/embed.json).

### 8.1 Rules

A rule has:

| Field | Meaning |
|---|---|
| `site` | The domain whose links are fixed, like `instagram.com`. It also covers every subdomain (`www.instagram.com`, `m.instagram.com`). |
| `host` | The fixer's domain, like `kkinstagram.com`. |
| `keep_query` | Whether the fixed link keeps the link's query string (`?...`). Default `false`: on the sites fixers cover, the post is in the path and the query is tracking (`?igsh=...`, `?s=20`), which the bot swaps for a fake (section 8.7). Set it for sites that need the query. |
| `upload` | Whether the bot tries to post the linked post's video itself, with the fixed link as the fallback (section 8.8). Default `false`. |

Every site is handled the same way; none is built in. A new server starts with these rules, all
not keeping the query. They are ordinary rules that mods can change or remove:

| Site | `site` | `host` | `upload` |
|---|---|---|---|
| Instagram | `instagram.com` | `kkinstagram.com` | `true` |
| Twitter | `twitter.com` | `fxtwitter.com` | `false` |
| Twitter (its newer domain) | `x.com` | `fxtwitter.com` | `false` |
| TikTok | `tiktok.com` | `tnktok.com` | `false` |
| Reddit | `reddit.com` | `rxddit.com` | `false` |
| Bluesky | `bsky.app` | `bskx.app` | `false` |

A rule stored before `upload` existed gets the value its site has in this table: `true` for
`instagram.com`, `false` for any other site.

Fixer services come and go; when one stops working, mods replace its host with `embeds add`.

### 8.2 Links

A **link** is a match of the URL rule of section 3.5 in the message text. A link is skipped when:

- it starts inside a code span (section 3.5);
- it is directly preceded by `<` (Discord's syntax for "no preview");
- it starts inside a spoiler. Spoilers are found left to right on the text outside code spans: a
  `||` opens one and the next `||` closes it (delimiters included); an unclosed `||` is plain text.

Each remaining link is fixed like this:

1. **Trailing punctuation** that ends the sentence rather than the link is dropped: while the
   link ends with one of `` . , : ; ! ? ' " * _ ~ > ``, or with `)` or `]` and has more of that
   bracket than of its opening one, drop that last rune. So `(see https://x.test/a).` links to
   `https://x.test/a`.
2. **Parts.** After `http://` or `https://` (any case) comes the **authority**, up to the first
   `/`, `?` or `#` or the end; then the **path**, up to the first `?` or `#`; then the **query**
   (with its `?`), up to the first `#`; the rest is the fragment.
3. **Host.** The link's host is the authority lowercased. An authority with `@` or `:` (user info
   or a port) matches no rule.
4. **Rule.** A rule matches when the host equals its `site` or ends with `.` + `site`. When several
   match, the one with the longest `site` wins. No rule: the link is not fixed.
5. **Path.** A path that is empty or just `/` (the site's front page) is not fixed.
6. The fixed link is `https://` + the rule's `host` + the path, exactly as written, + the query if
   the rule keeps it. The fragment is always dropped. When the bot posts a fixed link, a query the
   rule doesn't keep is swapped for a fake one (section 8.7).

### 8.3 Which messages, and what the bot does

Messages the pipeline doesn't look at (section 4.1, items 1, 2, 3 and 8: bots, webhooks including
the bot's own replays, system messages, forwards, the bypass prefix, DMs) are left
alone, and so is every message while `embeds_enabled` is off or, with `channels_cover` `everything`,
outside the channel list (item 6), and every message whose author is excluded from
`embeds` (section 2.4). Otherwise embed fixes are independent of
redaction: `enabled`, the pause and the channel lists don't affect them. Edited messages are not
looked at again.

With `embeds_mode` `replace`, the bot replaces the message instead (section 8.5), and only falls
back to the steps below when it can't. With `reply`:

1. Collect the fixed links in message order, dropping exact repeats, and keep the first 5. With
   none, stop. Repeats are found before faking queries (section 8.7), so a link posted twice is
   still fixed once.
2. Without Embed Links or Send Messages (Send Messages in Threads in a thread) in the channel, stop;
   the problem is logged, never shown in the channel.
3. Reply to the message with the fixed links, one per line and nothing else, without pinging
   anyone (the author included). If the cover-up replaced the message (section 4.5), reply to the
   replay instead, since the original is gone. When some links' rules upload, section 8.8 posts
   their videos first, and this reply holds only the links that weren't uploaded; with none left,
   it is skipped. The reply is at most 2000 characters (Unicode code points): going through the links
   in order, one that no longer fits is left out.
4. If every link that can show a preview was fixed, hide the previews of the message replied to
   (suppress its embeds; needs Manage Messages). An uploaded link counts as fixed. Links that can
   show a preview are all links except those in code spans or preceded by `<`; spoilered links count. A link left out by the
   limit of 5 or of 2000 characters counts as not fixed.
   Suppressing removes all of a message's previews, so a message
   that also links elsewhere keeps them. If hiding fails, log it and keep the reply.

### 8.4 Reading sites and hosts

What a mod types for a `site` or `host` is read as: surrounding whitespace trimmed, lowercased, a
leading `http://` or `https://` dropped, then everything from the first `/` on dropped (so a pasted
URL works). For a `site`, a leading `www.` is then dropped too. The result MUST be a domain: two or
more labels joined by `.`, each 1 to 63 of `a-z`, `0-9`, `-`, not starting or ending with `-`, 253
characters at most in all. A `host` MUST NOT be the rule's `site` or a subdomain of it. Anything
else is refused.

### 8.5 Replacing the message

With `embeds_mode` `replace`, the original message, tracking query included, is replaced by a copy
whose links are fixed:

1. **Fixed text.** Start from the message text or, when the cover-up redacts the message, from the
   censored text (section 4.4). Replace every link that section 8.2 fixes by its fixed link. Only
   the link as trimmed by step 1 of section 8.2 is replaced, so the punctuation dropped there stays
   after it. Links that section 8.2 skips (in code spans, after `<`, in spoilers) and links no rule
   fixes stay as written. There is no limit of 5. If no link was fixed, nothing in this section
   happens, and the cover-up runs as usual.
2. **Replay.** The bot replays the fixed text as in section 4.5: the same webhook, name, avatar and
   quote line, no pings, posted before the original is deleted, and taken down again if the delete
   fails. Unlike the cover-up, this doesn't depend on `enabled`, the pause or the channel lists. A
   message gets at most one replay: when the cover-up also redacts it, the one replay carries both.
3. The bot doesn't hide any previews: the original is gone, and the fixed links in the replay
   preview.

When the message can't be replaced, the bot falls back to steps 2 to 4 of section 8.3, replying to
the cover-up's replay if there is one. That happens when the message has attachments, stickers or a
poll, or opens a forum or media post (section 4.1, items 4 and 7); when the bot lacks Manage
Messages or Manage Webhooks; when the fixed replay text is over 2000 characters; or when posting the
replay fails. When it isn't known whether the replay was posted (section 4.5), the bot SHOULD NOT fall
back, since the fixed links may be in the channel already. If the cover-up redacted the message, it
is then replayed with the censored text
alone (section 4.5).

Fixing links uses no randomness, and faking queries (section 8.7) doesn't draw from the source of
section 4.3, so the draws of section 4.3 are the same in both modes. Shared cases:
[`cases/embed_replace.json`](cases/embed_replace.json).

### 8.6 A sticker for tracking junk

A link **has tracking junk** when section 8.2 fixes it, its query (step 2) has at least one
character after the `?`, and the rule matching it doesn't keep the query. Links that section 8.2
skips don't count.

When `tracking_sticker` is set and a message has a link with tracking junk, then after its embed
fix went out (the reply of section 8.3, or the replay of section 8.5):

1. **Cooldown.** If `tracking_sticker_cooldown` isn't 0 and the message's author
   got the sticker in this server less than that many seconds before this message's time, stop.
   Nothing is drawn.
2. **Chance.** Draw `roll = IntN(100)`; unless `roll < tracking_sticker_chance`,
   stop. A chance of 100 still draws. Like the draws of section 9.2, this one is separate from the
   others; it comes after the message's redaction draws.
3. The bot replies with the sticker and nothing else, without pinging anyone. It replies to the
   message the fix went to: the replay if there is one, else the original. If sending fails (say
   the sticker was deleted), the bot logs it and nothing is shown in the channel. If it succeeds,
   the author's last sticker time in this server becomes this message's time.

A message gets the sticker at most once, and never when its fix didn't go out. The last sticker
times MAY be kept in memory only: after a restart, everyone can get the sticker again. Shared
cases: the `tracking` section of [`cases/embed_replace.json`](cases/embed_replace.json).

### 8.7 Fake tracking tokens

A tracking token ties a shared link to whoever shared it. Instead of dropping it, the bot swaps in
a fake one, so the service gets junk back. When a link has tracking junk (section 8.6), each fixed
link the bot posts for it (the reply of section 8.3, the replay of section 8.5) ends with a **fake
query** instead of none: the link's query (section 8.2, step 2), with each character of each value
replaced by a random one of the same kind:

- `a`-`z` by one of `a`-`z`, `A`-`Z` by one of `A`-`Z`, `0`-`9` by one of `0`-`9`, each drawn
  uniformly and independently;
- the query splits at `&` into parameters, and a parameter's key runs up to its first `=`. Keys,
  parameters without `=`, the `?`, `&` and `=` characters, percent escapes (`%` and up to two
  characters after it, whatever they are) and every other character, non-ASCII letters included,
  stay as written.

So `?igsh=MzRlODBi&utm_source=ig_web_copy_link` might become
`?igsh=QwTkZ9Fs&utm_source=xq_oir_bmeu_kzpf`. Every link gets its own draws, also when the same
link appears twice. The draws don't come from the source of section 4.3, so they don't change which
words are redacted; they should come from the operating system's random source, so fakes can't be
predicted. Links whose rule keeps the query are never faked. Shared cases:
[`cases/fake_query.json`](cases/fake_query.json).

### 8.8 Uploading videos

Fixer previews are flaky: sometimes only a thumbnail shows, sometimes nothing. For links whose rule
has `upload` on, the bot posts the post's video itself, so Discord plays it like any upload. The
fixed link is the fallback whenever that doesn't work.

1. **Which links.** The fixed links of section 8.3, step 1 (so at most 5, without repeats) whose
   rule has `upload` on. Only with `embeds_mode` `reply`: with `replace` (section 8.5) nothing is
   uploaded, and the replay's fixed links preview as usual. Without Attach Files in the channel,
   nothing is uploaded; that is logged, never shown in the channel.
2. **Fetching.** For each of those links, the bot fetches the post at the link on its own site:
   `https://` + the link's host (lowercased) + the path, + the query only if the rule keeps it,
   built from the parts of section 8.2, step 2. So a tracking query is never sent. How the video is
   fetched is up to the implementation, but it MUST NOT keep the video once it's posted (no cache,
   no archive). A carousel's first video is taken. While fetching, the bot MAY show the typing
   indicator. A link is not uploaded when its post has no video (a photo), when the fetch fails
   (the site wants a login, limits the rate, or changed), or when the video doesn't fit the upload
   limit.
3. **Upload limit.** 20 MiB per file; 50 MiB in a server at Boost Level 2 and 100 MiB at Level 3.
   An implementation MAY use a lower limit (to bound its memory), and MAY pick or make a smaller
   version of the video to fit.
4. **Posting.** Each fetched video, in the order of its link, goes out as its own reply to the
   message of section 8.3, step 3 (the replay if the cover-up replaced the message), with the video
   attached, no text and no pings. Then the reply of section 8.3, step 3 goes out with the fixed
   links that weren't uploaded, including any whose video reply failed; with none, it is skipped.
5. **Previews** are hidden after all the replies, as in section 8.3, step 4.

## 9. Reactions to people


Mods can have the bot react to one person's messages with a reaction, some of the time: a
running joke on a member, like the `js` tally (section 5.2) is a running joke on a word. Rules are
listed in the server's `reactions` (section 2.2). Shared cases:
[`cases/reactions.json`](cases/reactions.json).

### 9.1 Rules

| Field | Rules |
|---|---|
| user | A user ID, not zero. |
| reaction | As in section 5.5. |
| chance | Whole percent, 1 to 100: how often the user's messages get the reaction. |

A new server starts with no rules. Two rules with the same user and the same reaction (compared as
stored) are not allowed; one user can have several rules with different reactions.

### 9.2 Reacting

Messages the pipeline doesn't look at (section 4.1, items 1, 2, 3 and 8: including those starting
with the bypass prefix) are left alone, and so is every message while `reactions_enabled` is off or,
with `channels_cover` `everything`, outside the channel list (item 6), and
every message whose author is excluded from `reactions` (section 2.4). Otherwise,
like tallies, reactions are independent of redaction: the pause, `enabled`, the channel
lists and attachments don't affect them. For each rule whose user is the message's author, in rule
order:

1. draw `roll = IntN(100)`;
2. when `roll < chance`, react with the rule's reaction, unless it is a spelled word (section 5.5)
   and the message already gets one, from a tally or an earlier rule: then it is left out.

Two spelled words side by side would read as one word, or lose a letter they share (Discord adds
each reaction once), so a message gets at most one from these rules, and a tally's comes first.
No other draws happen, and these are separate from the redaction draws of section 4.3 (an
implementation may use one random source for both, as long as each part's draws are in the order
given). A chance of 100 still draws. Reactions are added after the message's tally reactions, and
follow the same rules as section 5.3, step 4: on the replay if the cover-up replaced the message,
letters of a spelled word in order, the rest of a word skipped if one letter fails. A failure is
logged and never shown in the channel.

## 10. Dossiers

The agency can keep a file on each person who asks for one: a joke profile built from totals, never
from what anyone wrote. A server turns dossiers on with `dossiers_enabled` (section 2.2); then each
person decides for themselves. Shared cases: [`cases/dossiers.json`](cases/dossiers.json).

### 10.1 Enlisting

A person **enlists** in one server with `/cia dossier enlist` and from then has a file there, with
the time they enlisted. Their **days enlisted** are the whole days (86400 seconds) since then.

- `enlist` is refused while `dossiers_enabled` is off, for a person excluded from `dossiers`
  (section 2.4), and for a person who already enlisted. Its reply MUST say what is kept (section
  10.2), that no message text is kept, that days older than 90 are deleted, that anyone in the
  server can read the file, that mods can move it with the server to another bot account (section
  2.5), and how to delete it.
- `/cia dossier forget` deletes the person's file and everything in it, and takes them off the
  list. It works while `dossiers_enabled` is off. Without a file, it is refused.
- `/cia dossier view [agent:] [share:]` shows the file of `agent` (a user; default: the person
  asking), rendered as section 10.4 says. It is refused while `dossiers_enabled` is off, and for a
  person who hasn't enlisted or is excluded from `dossiers`; the reply doesn't say which. With
  `share:true` the reply is visible to the channel. Like every reply, it never pings anyone.

Turning `dossiers_enabled` off stops recording and viewing; files are kept, and still lose their old
days (section 10.2). Excluding someone from `dossiers` does the same for their file.

### 10.2 Recording

Each message that tallies would look at (section 5.3: not the messages of section 4.1, items 1, 2,
3 and 8, nor any outside the channel list with `channels_cover` `everything`), in a server with
`dossiers_enabled` on, from an author who enlisted there and isn't excluded from `dossiers`, and,
when `dossier_channels` isn't empty, in one of those channels (a thread's message by the thread's
parent channel), adds
to the author's totals for its **day**: its Discord timestamp in whole days since the Unix epoch
(UTC). Like tallies, recording ignores the pause, `enabled` and the other switches. A day's totals:

| Total | What one message adds |
|---|---|
| messages | 1. |
| hours | 1 to the hour (UTC, 0–23) of its timestamp. |
| channels | 1 to its channel; a thread's message counts toward the thread's parent channel. |
| replies | 1 to the author of the message it replies to, when that is known, isn't a webhook, and isn't the author. |
| redactions | 1 when the cover-up replaced it (section 4.5). |
| scored | 1 when it was scored for interests (section 10.3). |
| interests | 1 to its interest, when it has one (section 10.3). |

Message text MUST NOT be kept, nor anything else about a message. A file covers the **window**: the
90 days up to and including today. Days before it MUST be deleted at least once a day, in every
server, whether `dossiers_enabled` is on or off. A failure to record is logged and never shown.

### 10.3 Interests

A server's **interests** are the built-in ones below, in this order, then its `dossier_interests`
in their order. Each has examples: a built-in interest those below, and a server's own interest
those of its `dossier_examples` entry, or without one, the interest itself.

| Interest | Examples |
|---|---|
| gaming | video games, playing games, gaming, boss fight |
| music | music, songs and albums, concerts |
| movies and TV | movies, tv shows, watching a series |
| anime | anime, manga |
| books | books, reading a novel |
| food | food, eating, restaurants, pasta and pizza |
| cooking | cooking, recipes, baking, made dinner from scratch |
| sports | sports, football match, basketball game |
| fitness | working out, gym, running |
| programming | programming, code, software bugs |
| tech | computers, phones and gadgets, technology, internet and vpn |
| AI | artificial intelligence, chatbots, machine learning |
| crypto | crypto, bitcoin, blockchain |
| money | money, stocks and investing, prices |
| work | work, my job, boss and coworkers |
| school | school, homework, exams |
| politics | politics, elections, government, senate passed a bill |
| news | news, current events |
| science | science, physics, biology |
| space | space, rockets, planets |
| conspiracy theories | conspiracy theories, cover-up, aliens |
| weather | weather, rain, forecast |
| travel | travel, vacation, flights |
| cars | cars, driving |
| pets | pets, cats, dogs |
| memes | memes, jokes |
| art | art, drawing, design |
| health | health, doctor, sleep, feeling tired or sick |
| dating | dating, relationships |
| languages | languages, grammar, translation |
| history | history, ancient times, wars |

Messages are scored against interests with the topic model (section 11), each interest a topic:
a scored message gets a score from -1 to 1 for each interest, its best match among the interest's
examples (section 11.2). Its **interest** is the one with the highest score, the first listed on a
tie, when that score is at least 0.35; below that it has none. A message the model can't score
(one of fewer than two words) isn't scored. While the model isn't ready, no message is scored.

### 10.4 The file

A file is rendered from the person's totals summed over the window, with no language model. Its
lines, joined with `\n`:

1. `**FILE #<number> — <NAME>** · Clearance: <clearance>`. `<number>` is the user ID modulo 10000,
   as 4 digits with leading zeros. `<NAME>` is the person's display name in the server, with
   Markdown escaped, in upper case letter by letter (a letter whose upper case is more than one
   letter, like `ß`, stays). `<clearance>` is `PROVISIONAL` under 14 days enlisted, `RESTRICTED`
   under 60, else `COMPARTMENTED`.

With no messages in the window, the file is that line, then `No activity on file yet. The agency is
patient.`, then `Threat level: **GREEN**`. Otherwise these lines follow:

2. `• Interests: ` and one of:
   - `not assessed (the topic model is <state>)`, when no message in the window was scored and the
     implementation has no model ready; `<state>` says why, like `off`;
   - `none established yet`, when no message counts toward one of the server's interests now
     (counts toward interests the server dropped are not shown);
   - the top 4 interests by count, each `<interest> <share>`, joined with ` · `, where each share
     is of the scored messages.
3. `• Activity: <messages> messages in 90 days` (`message` for 1), then, with at least 20 messages,
   ` · ` and the pattern below.
4. `• Channels: ` and the top 4 channels, each `<#id> <share>` of all messages, joined with ` · `.
5. Only when there are replies: `• Known associates: ` and the top 4, each `<@id> (<count>)`,
   joined with ` · `.
6. `• Redactions: <redactions>`, then, when the person has a count in a tally and isn't excluded
   from `tallies`, ` · top tally: <name> (<count>)` for their highest count (ties: the tally name
   first in byte order).
7. `Assessment: <assessment> Threat level: **<level>**`.

Numbers of 1000 or more have commas between groups of three digits (`1,204`). A **share** is the
whole percent rounded half up, `(200 × count + total) div (2 × total)`, then `%`. **Top** means
highest count first, ties by the key's text in byte order (an ID as its decimal digits).

**Pattern.** For each starting hour `s` (0–23), its window's count is the sum of the hours `s` to
`s + 3`, wrapping past midnight. The **peak** is the first `s` with the highest count and the
**quiet** the first with the lowest. When `2 × peak count ≤ 3 × quiet count`, the pattern is
`spread across the day, no quiet period` and its phrase `no observable rest period`. Otherwise it is
`most active <peak window> · quietest <quiet window>`, each window written `HH:00–HH:00 UTC` (start
and start + 4, modulo 24); its phrase depends on the peak's middle hour `m = (peak + 2) mod 24`:
`nocturnal activity` when `m ≥ 22` or `m < 4`, `early-morning activity` when `m < 9`, else
`regular daytime activity`.

**Assessment.** Traits, in this order, where `d` is the days enlisted, at least 1 and at most 90:

- `high-volume output` when `messages ≥ 25 × d`, else `low-volume output` when `messages < 2 × d`;
- the pattern's phrase, when there is a pattern;
- when interests are shown (line 2, third case): `a persistent interest in <interest>` for the top
  one when `10 × its count ≥ 3 × scored`, else `broad interests`.

With traits, the assessment is `Subject exhibits <traits>.`, the traits joined with `, ` and the
last with ` and `. Without, it is `Subject's profile is unremarkable, which is itself remarkable.`
With replies, ` Frequent contact with <@id> noted.` follows, for the top associate.

**Threat level**, from the redactions: `GREEN` with none, `YELLOW` when `100 × redactions < 5 ×
messages`, `ORANGE` when `100 × redactions < 15 × messages`, else `RED`.

### 10.5 Reactions

When a message is recorded (section 10.2) and its interest (section 10.3) has an entry in
`dossier_reactions`, the bot reacts to it with that reaction: on the replay if the cover-up
replaced the message, after its tally reactions and reactions to people (sections 5.3 and 9), and
like them (section 5.3, step 4). A spelled word (section 5.5) is left out when the message already
gets one. `reactions_enabled` and exclusions from `reactions` don't affect it; it goes with the
dossier. A failure is logged and never shown in the channel. The reaction shows anyone in the
channel what the message counted toward, as the person's file would.

## 11. Topics

A topic model tells what a message is about. Keyword redaction (section 4.6), topic tallies
(section 5.3) and dossier interests (section 10.3) use it. Shared cases:
[`cases/topics.json`](cases/topics.json).

### 11.1 The model

An implementation MAY have a **topic model**: a text-embedding model running on the bot's own
machine. Messages MUST NOT be sent anywhere else for it. The model turns a text into a vector, and
the **similarity** of two texts is the cosine of the angle between their vectors, from -1 to 1. The
default thresholds (a tally's topic threshold, section 5.1, and 0.35 in section 10.3) are tuned for
`sentence-transformers/all-MiniLM-L6-v2`, so an implementation SHOULD use that model, or one whose
similarities read the same way. How the model is chosen, installed or turned off is up to the
implementation, and it MAY load after the bot has started.

The model is **ready** once it's loaded. Until then, and for good when there is none, it has a
**state** that says why, like `off`, `loading` or `not available`. While it isn't ready, keyword
redaction picks random words, topic tallies count by their words and no dossier message is
scored; nothing is looked at again once it's ready.

### 11.2 Scoring

A message's **plain text** is its words (section 4.6, step 3) joined by single spaces: no code,
links, mentions, timestamps or custom emoji. A message with fewer than two words isn't scored:
`lol` or `same` says nothing about a topic. Otherwise, a **topic** (a list of examples) gets a
**score** for the message: the highest similarity between the plain text and any of its examples.

### 11.3 Key words

A message's **candidate words** are found without the model:

1. Take the message's words (section 4.6, step 3) and trim the non-word runes (section 3.2) off
   both ends of each; what's left is a **span**, and a word with nothing left is dropped. So
   `(pizza!)` gives `pizza`, and `cat's` stays whole.
2. A span's **key** is its text lowercased (section 3.3), with each `’` (U+2019) replaced by `'`.
3. A span is dropped when its key has fewer than 3 letters (category L) or is a stopword (below).
4. Spans with the same key are one candidate, which appears at each of them. Candidates are in the
   order of their first span.

With a ready model, the candidates are **ranked**: by the similarity between each candidate's key
and the message's plain text (section 11.2), highest first, the one whose first span comes first
on a tie. The first is the message's **key word**. A message of one word can have key words,
though it can't be scored.

**Stopwords**, compared with keys:

```
a about above after again against all also am an and any are aren't as at be because been before
being below between both but by can can't cannot could couldn't did didn't do does doesn't doing
don't down during each few for from further get gets getting got gonna gotta had hadn't has hasn't
have haven't having he he'd he'll he's her here here's hers herself him himself his how how's i i'd
i'll i'm i've if in into is isn't it it's its itself just let's like me more most much must mustn't
my myself no nor not now of off on once only or other ought our ours ourselves out over own same
shan't she she'd she'll she's should shouldn't so some such than that that's the their theirs them
themselves then there there's these they they'd they'll they're they've this those through to too
under until up us very was wasn't we we'd we'll we're we've were weren't what what's when when's
where where's which while who who's whom why why's will with won't would wouldn't you you'd you'll
you're you've your yours yourself yourselves yeah yes yep nope nah okay ok lol lmao lmfao rofl omg
wtf idk imo imho tbh ngl fr btw rn smh haha hahaha hehe uh um hmm oh ah wow really actually
literally thing things stuff something anything everything nothing someone anyone everyone guys dude
bro one two still even ever never always maybe probably though thanks thank please sure right well
good bad new old know think want wanna need make made say said see saw look going come came today
tomorrow yesterday tonight time day week year im ive dont cant wont didnt doesnt isnt thats
```

## 12. RAADS-R tracker

A member can save one self-reported RAADS-R total per server. The bot stores it across restarts.
It keeps no history, asks no questionnaire questions and offers no interpretation of the score. It
can link to a page elsewhere where people take the questionnaire; the bot never sees their answers.
A saved score is not private: anyone in the server can see it on the leaderboard (section 12.1).

- `/cia raads set score:` takes a required integer from 0 through 240 inclusive. Save it under the
  server ID and caller's user ID, replacing any previous score, and reply
  ``Saved your RAADS-R score: N. Anyone in this server can see it with `/cia raads leaderboard`.``
  For a missing, non-integer or out-of-range score, leave the record unchanged and reply
  `Enter a whole number from 0 to 240.`
- `/cia raads view` replies `Your RAADS-R score: N.` Substitute the saved number for `N` in both replies.
- `/cia raads forget` deletes the record and replies `Deleted your RAADS-R score.`
- With no record, both `view` and `forget` reply `No RAADS-R score saved in this server.`
  A score of zero counts as a saved score.
- `/cia raads take` replies ``Take the RAADS-R at <URL>, then save your total with `/cia raads set`.``,
  with the `CIABOT_RAADS_URL` value (section 2.1) for `URL` and the angle brackets kept, so Discord
  shows no preview. Without one it replies `This bot has no RAADS-R link set up.` Neither reply
  changes the saved score.

Every RAADS-R reply, including errors, MUST be ephemeral and MUST NOT ping anyone. Members can
only change or delete their own score in the current server. No command in this group takes a
target user, even for mods. Scores MUST stay out of logs, dossiers and tally leaderboards. Data
files carry them (section 2.5); importing a settings file leaves them unchanged.

### 12.1 Leaderboard

Anyone in the server can use `/cia raads leaderboard`, even without a saved score. It takes no
options and changes nothing. It lists every member with a saved score in this server: there is no
joining or leaving it, and the only way off it is `/cia raads forget`.

Sort by score from highest to lowest, including zero, then by lower numeric user ID. Take the
first 10 and number them from 1. Reply with `RAADS-R leaderboard` on the first line, then one line
per entry in the form `1. <@ID> — N`, using the member's ID and score. If nobody has a saved
score, reply `Nobody has saved a RAADS-R score in this server yet.`

## 13. Sync

Several bots, each run by its own operator, can share a server. Sync keeps everything they save for
that one server the same on every bot: the settings and tallies (section 2.3), and everything a data
file carries (section 2.5): the pause, tally counts, dossiers and RAADS-R scores. Webhooks and what
an implementation keeps only in memory are not synced. Only the server that holds the sync channel
is synced. A bot's other servers are never sent or changed. In that server the bots take turns: one of
them acts on each message, and the others leave it alone (section 13.6).

### 13.1 Setup

`CIABOT_SYNC_CHANNEL` (section 2.1) names a text channel, and `CIABOT_SYNC_PEERS` lists the user IDs
of the other bots to sync with. Each operator sets both, naming the same channel. When the bot is
ready, it checks the channel:

- The channel MUST exist and be a text channel in a server the bot is in.
- That server's `@everyone` role MUST NOT be able to view it, after the channel's permission
  overwrites, because sync messages carry dossiers and scores.
- The bot MUST be able to view it, send messages, attach files and read its history.

If a check fails, the bot logs an error naming the problem and does no syncing until it restarts. A
bot MAY instead make a check again that failed for a reason that can pass, such as an outage.
Its other work goes on as normal.

### 13.2 Sync messages

A bot sends its changes as messages in the sync channel, each with one attachment named `sync.json`
of at most 8 MiB, and text that pings nobody. The attachment is a UTF-8 JSON object:

| Key | JSON type | Holds |
|---|---|---|
| `ciabot_sync` | number | `1`. |
| `server` | string | The synced server's ID, as a decimal string. |
| `events` | array of objects | The changes, in order: at most 1000. Each has a `type` and the keys below. |

User IDs, message IDs and times are written as in data files: IDs as decimal strings, times as Unix
seconds that MAY have fractions. `counts`, `days` and `totals` are written as data files write them.

| `type` | Keys | Means |
|---|---|---|
| `settings` | `file`: a settings file (section 2.3), as a string | The server's settings and tallies are exactly the file's. |
| `pause` | `pause`: as in a data file | The pause is this. |
| `count` | `tally`, `user`, `message`, `at` | The message `message`, sent by `user` at `at`, counted once for the tally (section 5.3). |
| `counts` | `tally`, `counts` | The tally's counts are exactly these. |
| `record` | `user`, `message`, `day`, `totals` | The message `message` added `totals` to the dossier day `day` of `user` (section 10.2). |
| `dossier` | `user`, `enlisted`, and optionally `days` | `enlisted` `null`: the person has no file. Otherwise they enlisted at `enlisted`. With `days`, their days are exactly these; without it, their days stay as they are. |
| `raads` | `user`, `score` | The person's RAADS-R score is `score` (0 through 240), or none for `null`. |
| `state` | `settings`: a settings file, as a string; `data`: a data file (section 2.5), as an object | The server is exactly this (section 13.5). |

### 13.3 Sending

Whenever the synced server's records change on a bot, by a command, an import or a message it
counts or records, the bot sends an event for the change:

- **Settings or tallies changed**, by any command or a settings import (a tally deleted included):
  `settings`, with the server's settings file as `/cia-admin export` would write it.
- **The pause changed:** `pause`.
- **A message counted for a tally:** `count`. **A message recorded in a dossier:** `record`, with
  only that message's totals.
- **A tally's counts reset:** `counts`, with none.
- **Someone enlisted:** `dossier` with `enlisted` and no `days`. **Someone deleted their file:**
  `dossier` with `enlisted` `null`.
- **A RAADS-R score saved or deleted:** `raads`.
- **A data file imported:** `pause` when the file has one, `counts` for each tally it changes,
  `dossier` with `days` for each person in it, and `raads` for each score in it.

A bot MAY gather changes for up to 10 seconds into one message. In each message, `count` and
`record` events come first. The other events carry the value when the message is sent, and a bot
MAY send only the last event for each thing they name (section 13.4). Changes the bot makes by
applying sync messages are not sent again. A message that fails to send is tried again, at least
once a minute, until it goes out or the bot stops.

### 13.4 Applying

The bot reads every message in the sync channel that is from itself or from a bot in
`CIABOT_SYNC_PEERS`, and has a `sync.json` whose `ciabot_sync` is `1` and whose `server` is the
channel's server. Everything else in the channel is ignored. It applies each such message once, its
own included, events in order. An event that is invalid, or that names a tally the server doesn't
have, is skipped and logged. The rest of the message still applies, and an unknown `type` is
skipped without a log. A `sync.json` that isn't valid JSON, or is over 8 MiB, is ignored whole.

An event's **version** is its message's ID, then its position in `events`. A higher version is newer.

- **`count` and `record`** add up, once per message. The bot remembers, for at least 14 days, each
  message it counted for each tally and each message it recorded, whether it did so itself or
  through an event. An event for a message it remembers does nothing, and neither does counting or
  recording such a message itself (section 5.3, 10.2). Otherwise, `count` adds 1 to
  the person's count and makes their last count time the later of theirs and `at`, cooldown or not,
  and `record` adds `totals` to the person's day, if they have a file and the day is in the window.
  Events for messages more than 14 days old (by message ID) do nothing.
- **The other events** set a value. Each names one thing: the settings, the pause, one tally's
  counts, one person's file, or one person's RAADS-R score. The bot remembers the version of the
  newest event it applied for each thing, and applies an event only if it is newer. `settings`
  imports the file as `/cia-admin import` would, except that the server's tallies become exactly
  the file's, so a tally missing from the file is deleted with its counts. A file this bot refuses
  skips the event. `counts`, `dossier` and `raads` replace that one thing, as importing a data file
  does, and `dossier` with `null` deletes the file and everything in it.

The bot remembers the newest sync message it applied. Once ready, it reads the channel's messages
after that one, oldest first, and applies them, then goes on to apply new messages as they arrive.
The first time, with nothing remembered, it starts after the newest message in the channel and
applies none of the earlier ones.

### 13.5 Pushing

**`/cia-admin sync push`** (mods) sends one `state` event with this bot's settings file and its data
file (everything section 2.5 says an export writes). It works only in the synced server, while sync
is running. Anywhere else it replies `Sync isn't set up for this server.`, and with a data file over
8 MiB it is refused like an export. Otherwise it replies `Sent this bot's settings and data to the
other bots. Every bot will match this one once it reads them.`

A `state` event is newer than every earlier event of every kind. Each bot, the sender included,
imports `settings` as a `settings` event would. It then imports `data` as a data file, and deletes
what the file leaves out: the counts of tallies not in it, the files of people not in it, and the
scores of people not in it. Afterwards an event older than the `state` event is not applied, except
`count` and `record` events for messages the bot doesn't remember.

Push from one bot once, after setting up sync, so every bot starts from the same records, and again
whenever bots have drifted apart.

### 13.6 Acting

While sync is running, one bot acts on each message in the synced server. Acting is everything the
bot does with a message there: the cover-up (section 4), counting it and reacting for tallies
(section 5.3), embed fixes, uploads and the tracking sticker (section 8), reactions to people
(section 9) and recording it in a dossier (section 10.2). A bot that doesn't act on a message does
none of that, and gets its counts and records from the acting bot's sync events. Commands are not
messages: each bot answers its own.

The **candidates** for a message are:

- the bot itself, unless `CIABOT_SYNC_ACT` is `false`;
- each bot in `CIABOT_SYNC_PEERS` that is a member of the synced server and whose status there is
  online when the message arrives. Idle, Do Not Disturb and offline are not.

Each candidate's **score** is the first 8 bytes of the SHA-256 of the UTF-8 text
`<message ID>:<candidate's user ID>` (both in decimal), read as an unsigned big-endian number. The
candidate with the highest score acts, and on a tie the one with the lower user ID. With no
candidates, no bot acts. A bot acts on the message only if it is the one picked.

A bot whose `CIABOT_SYNC_ACT` is `false` sets its status to Idle, so the other bots leave it out.
Every other bot keeps its status online.

Seeing the other bots' status needs the `GuildPresences` intent (section 7). If Discord refuses it,
the bot logs an error saying to switch it on, and goes on without it: syncing works, and every peer
counts as offline, so the bot acts on every message unless `CIABOT_SYNC_ACT` is `false`.

For the bots to agree, each MUST list every other in `CIABOT_SYNC_PEERS`. While a bot is coming
online or going offline, the others may for a moment disagree about whether it is a candidate, so
a message can be acted on twice or not at all. Acted on twice, sync still counts and records it
once.

While sync isn't running because a check in section 13.1 failed, the bot acts on every message. While
sync is still starting, which includes making a failed check again, a bot that knows which server the
channel is in picks as above.

## 14. Changing the spec

A PR that changes behavior updates this file and adds or adjusts cases in `spec/cases/` in the same
PR. A PR that builds a **planned** section removes its marker and adds cases for it. When an
implementation and this spec disagree, the spec wins unless the PR changes the spec.

### 13.7 Role handshake (startup proof of concept)

A bot MAY opt into the role handshake. Operators configure a private text channel as in section
13.1, plus `CIABOT_SYNC_ROLE_GUILD` and `CIABOT_SYNC_ROLES`. Go and Python can set
`CIABOT_SYNC_ROLE_PEERS` to give the handshake a separate trusted bot list. If omitted, use
`CIABOT_SYNC_PEERS`. A role-only participant such as Swift uses `CIABOT_SYNC_PEERS` for the
handshake and does not join state sync or the message election.
The roles are `video` (video handling) and `dossiers` (dossier collection and aggregation).
Setting the role list to `none` announces an empty list and observes other claims. With both
role settings absent the handshake is off. If the sync channel checks fail, or the channel belongs
to a different server, the bot MUST neither post nor consume role claims there.

On startup, after validating the channel, the bot posts a single UTF-8 JSON attachment named
`roles.json`, at most 1024 bytes. The message's text may describe the attachment and MUST NOT
ping anyone. See the [version 1 example](roles-v1.json). This attachment has four required fields:

| Key | JSON type | Value |
|---|---|---|
| `ciabot_roles` | integer | `1` |
| `server` | string | The server's Discord ID in decimal. |
| `channel` | string | The sync channel's Discord ID in decimal. |
| `roles` | array | The complete list of claimed role names. The list can be empty. Unknown names and duplicates invalidate the announcement. |

The real Discord message author identifies the claimant. Accept a message only from this bot or
a bot in the trusted role peer list, in the configured channel, with exactly one attachment named
`roles.json` and with matching server and channel IDs in the JSON. Ignore webhook posts, malformed
claims, and unrecognized protocol versions. An announcement contains no user activity or sync
records. The `sync.json` protocol and its database cursor are independent of role announcements.

Each bot reads recent announcements when it starts and continues to read new ones. For each
claimant, its highest Discord message ID replaces its entire previous list, including any
withdrawn roles. A claim expires 10 minutes after the timestamp encoded in its message ID.
Bots refresh their announcement every 5 minutes, and retry a failed send on a later poll.
Among unexpired claimants for a role, the lowest numeric bot user ID is its owner. Roles with
no eligible claim are unclaimed. Bots can temporarily see different owners while messages are
in flight. The handshake uses the channel history and message IDs without relying on presence.

In this proof of concept bots log the resolved owners. The outcome does not authorize commands,
change the section 13.6 message election, route tasks to peers, or enable or disable any feature.
Servers outside the configured handshake server participate in none of it.
