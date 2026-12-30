# CIABot: Python implementation

A community rewrite of CIABot in Python with [discord.py](https://discordpy.readthedocs.io/). It
follows [spec/SPEC.md](../../spec/SPEC.md) and passes every shared case in
[spec/cases/](../../spec/cases/) (`tests/test_spec_cases.py`). It runs in production on its
maintainer's own server, set up with the kit in [Running it](#running-it). CI never publishes or
deploys anything: the server builds the bot from its own checkout.

> **Where it differs from the spec.** Matching, redaction and replays (spec sections 3 and 4) match
> exactly. A few features go beyond the spec on purpose, and some details still differ: see
> [Spec gaps](#spec-gaps).

The glowiest bot in all of Discord. Every so often "the government" deletes your message and replays a censored copy under your own name and avatar. It also keeps per-word reaction tallies with leaderboards, fixes link previews, reacts to chosen people now and then, ~~and props up based puppet dictators in South American countries~~.

One running bot serves any number of servers, each with its own settings.

## What it does

### The cover-up

- **Trigger words.** Moderators choose them per server (`/cia-admin words add`). The bot rolls for each trigger word in a message, in order, and each later one is more likely to be redacted: 20% for the first, +15 points for each next one, up to 90%. With three trigger words, that's 20%, 35% and 50%. Not redacting anything is a normal outcome.
- **Random messages.** A message with no trigger words is picked 0.5% of the time. In a picked message, each word is redacted with 8%, and at least one always is. Set the chance to 0 to turn this off. With `/cia-admin set random_mode:keywords` (see [Topics](#topics)), the bot redacts the message's key word instead: "we're getting pizza tonight" becomes "we're getting `[REDACTED]` tonight".
- **The replacement.** Each redacted word becomes a randomly picked style, like `` `[REDACTED BY CIA]` `` or `` `[MESSAGE SCRUBBED BY THE CCP]` ``; moderators can edit the list. The bot posts the censored copy through a channel webhook, under the author's server nickname and avatar. A reply starts with a quote line linking the message it replied to. The censored copy never pings anyone.
- **Nothing gets lost.** The bot posts the copy first and deletes the original only once that worked; if the delete fails, it takes the copy down again. A copy that would go over Discord's 2000-character limit means the message is left alone. Without the Manage Webhooks permission, the copy is posted by the bot itself, naming the author. Without Manage Messages, the bot leaves messages alone and says so in its logs.
- **What's never redacted:** code and code blocks, links, mentions, `@everyone`, timestamps and custom emoji. Messages that have attachments, stickers or polls, system messages, forwards, and the opening message of a forum or media post are left alone.
- **The bypass prefix.** Start a message with `>>` and the bot ignores it completely: no redaction, no tally count or reaction, no embed fix and no reaction to you. Mods can change the prefix or turn it off with `/cia-admin set bypass_prefix`.

Words match whatever their case or surrounding punctuation (`BOMB!` matches `bomb`, `bombastic` doesn't), and phrases like `dirty bomb` work. A word added with `match:substring` matches inside other words too.

### Tallies

A tally is a named counter with its own words, reaction and leaderboard. When a message contains one of a tally's words, the bot reacts with the tally's emoji and adds one to the author's count. That happens once per message, however many times the word appears. Tallies count even when redaction is off, paused or not allowed in the channel, but not in messages that start with the bypass prefix. A reaction can be an emoji, a custom server emoji, or a word of up to 10 different letters in letter emoji (🇧🇦🇩). When creating a tally you can type the word as plain letters (`bad`) instead.

Every server starts with the `js` tally, the Programmer ɴᴜʟʟposting "js bad" running joke: anything containing "js" (nodejs, .jsx) gets 🇧🇦🇩, except messages with a link. Moderators can change or delete it, and once deleted it doesn't come back.

To change a tally, `/cia-admin tally edit name:js` opens a form with its words, reaction, leaderboard header, cooldown and whether messages with links count, all filled in. Change what you like and submit: everything is checked first and saved at once, and the reply lists what changed. A word followed by `(substring)` matches inside other words, as `tally list` shows it. Only the fields you touch are saved, so another mod's change made while the form was open stays.

A tally's [topic](#topics) has its own form, `/cia-admin tally edit-topic name:`, with the examples, the threshold, and a message to try: fill that in and the reply also says how the message scores with the settings you just saved, so you can tune a topic in one place.

### Embed fixes

Links to Instagram, Twitter, TikTok, Reddit and Bluesky barely preview in Discord. When a message links to one of them, the bot swaps in the same link on an embed-fixer site, which Discord previews with the picture or video, with a fake tracking token in place of the real one (see below). How depends on `/cia-admin set embeds_mode`:

- **`replace`** (new servers): the bot reposts the message under the author's name and avatar, like a redaction, with the links fixed, and deletes the original, tracking links and all. If the message also gets redacted, it's one repost with both. When it can't repost (no Manage Webhooks or Manage Messages, an attachment, a forum post's opening message, or a repost over 2000 characters), it replies instead.
- **`reply`** (servers the bot knew before replace mode existed): the bot replies with the fixed links and hides the original's broken preview. If the message also links somewhere else, its other previews stay. For sites set to upload videos (Instagram, to start with), it posts the video itself instead of the fixed link: see [Videos](#videos).

Either way, it leaves alone links in code, links in `<…>` (Discord's "no preview" syntax) and spoilered links. Like tallies, this ignores the redaction settings, but not the bypass prefix.

Every server starts with these fixes, and mods can change, remove or add any site with `/cia-admin embeds`:

| Site | Fixer | Uploads videos |
| --- | --- | --- |
| Instagram (`instagram.com`) | `kkinstagram.com` | yes |
| Twitter (`twitter.com` and `x.com`) | `fxtwitter.com` | no |
| TikTok (`tiktok.com`) | `tnktok.com` | no |
| Reddit (`reddit.com`) | `rxddit.com` | no |
| Bluesky (`bsky.app`) | `bskx.app` | no |

A fix covers the site's subdomains too (`www.`, `m.`, `old.reddit.com`). The fixed link keeps the path. What comes after `?` is tracking on these sites (`?igsh=…` ties the link to whoever shared it), so instead of dropping it, the bot makes up a fake one: every letter and digit in each value is swapped for a random one of the same kind, keeping the names and the shape, so `?igsh=MzRlODBi&utm_source=ig_web_copy_link` becomes something like `?igsh=QwTkZ9Fs&utm_source=xq_oir_bmeu_kzpf`. Each link gets its own fake, and the real token never gets posted. Add a site with `keep_query:true` if it needs its query as it is. Fixer sites come and go: if one stops working, `/cia-admin embeds add` the site again with another fixer.

#### Videos

Fixer previews are flaky: sometimes only a thumbnail shows, sometimes nothing. So in `reply` mode, for a site with uploads on, the bot fetches the post's video itself with [yt-dlp](https://github.com/yt-dlp/yt-dlp) and replies with the video attached, which Discord plays like any upload. Each video is its own reply, with no text, and the links it couldn't upload follow in one more reply. The link is the fallback whenever the video doesn't work out: a photo post, a post that needs a login, a site that blocks the bot or changed, a video too big to upload, or a fetch that takes over a minute. While it fetches, the channel shows the bot typing.

- Uploads work for links to a video on Instagram, TikTok, Facebook, Reddit and Twitter/X. A rule with `upload` on for any other site, Bluesky included, posts its link at once, and so does a link to anything else (a profile, a photo post, a live stream). On Twitter/X that goes for GIFs too. Of a post with several attachments, the first video is posted, counting from the one the link names (`/photo/2`).
- The bot fetches the post from the site itself (`instagram.com`), without the tracking junk, so the real token never leaves the server either. yt-dlp gets an address made of the ids in the link, and may only use that site's extractors.
- The video is held in memory until it's posted, then dropped: nothing is saved (the smaller-version case below also writes temp files, deleted right after). One video is fetched at a time.
- The size limit is the server's upload limit: 20 MB, or 50 MB from Boost Level 2. This bot never goes over 50 MB, to bound its memory.
- What gets posted is H.264, so it plays in every Discord client, phones included: the best single file with the video's own sound that fits. The file's own header has to say so, whatever yt-dlp calls it, and a file that isn't an MP4 video by its header gets the link. When none fits and `ffmpeg` and `ffprobe` are installed (the Docker image has them), the bot joins a smaller H.264 version's video and sound without re-encoding, and failing that re-encodes the video to H.264/AAC sized to the limit (480p, or 360p when that leaves too little bitrate). A VP9, AV1 or HEVC version is never joined as it is: recent Instagram reels list only VP9 below the full file, so a reel too big to post whole is re-encoded. Without ffmpeg, such a video gets the link.
- A re-encode runs on the video as the bot downloads it, with one decoder and one encoder thread, and gets 3 minutes. It isn't tried for a video over 4 and a half minutes, a source known to be over 150 MiB (50 MiB when its header comes last) or more than 1920 pixels on a side, or one that would need under 300 kbit/s of video to fit: those get the link. Other videos wait for it as for any upload, and get their link after 90 seconds. ffmpeg takes about 120 MB more memory while it runs, and its output sits in the temp folder until the bot has read it. An audio track, and a source whose header comes last, sit there too while ffmpeg reads them, at most 50 MiB each.
- The bot downloads videos itself, over https from public addresses only, and hands ffmpeg and ffprobe the bytes: they never connect anywhere. No proxy is used, by the bot for videos or by yt-dlp, whatever `HTTPS_PROXY` says. A source that sends nothing for 20 seconds ends the job.
- On Linux with CPython (the Docker image and a plain `pip install`), each yt-dlp may allocate 160 MiB and each ffmpeg or ffprobe 256 MiB (yt-dlp needed about 60 with `curl_cffi`, and a 1080p re-encode well under 128); one that wants more fails, and the link goes out. With Linux 6.7 or later, yt-dlp can only connect to port 443 (and 53) over TCP, and ffmpeg to nothing. They run without core dumps, and are the first to go if the service runs out of memory. When a tool ends, the processes it started in its process group are stopped too. Under Elide the tools run without these limits.
- At startup the bot makes itself undumpable, so other programs of the same user can't read its token from `/proc`.
- `python -m ciabot video [--limit MiB] <link>` fetches one video the way an upload would and reports what it got, without Discord. Use it to check a host: `--limit 1` makes it pick a smaller version, or re-encode when the site has none in H.264. It says which of yt-dlp's formats it used and whether it re-encoded, and how long that took tells you whether the host is fast enough. In Docker: `docker compose exec ciabot python -m ciabot video <link>`.
- It needs the **Attach Files** permission; without it, the bot posts links and logs a warning. In `replace` mode nothing is uploaded: the repost's links preview as usual.
- Turn uploads on or off for a site with `/cia-admin embeds add site:… host:… upload:true` (or `upload:false`). Without yt-dlp (`CIABOT_YTDLP=off`, or not installed), the bot posts links only.

Instagram rate-limits and sometimes asks for a login from cloud servers. When it does, those links fall back to the fixer; nothing breaks. Keep yt-dlp current: the image pins a version that Dependabot checks for daily. Once CI passes on Dependabot's pull request, `.github/workflows/yt-dlp-automerge.yml` merges it, which publishes a release that servers on [release updates](#updates) install. It merges only a pull request that changes nothing but the yt-dlp version, and only once the repository's automerge app is set up ([Keeping yt-dlp current](#keeping-yt-dlp-current)); until then, such pull requests wait for a person.

##### TikTok and Facebook

Uploads work for TikTok and Facebook links too, once a mod turns them on:

```
/cia-admin embeds add site:tiktok.com host:tnktok.com upload:True
/cia-admin embeds add site:facebook.com host:facebed.com upload:True
/cia-admin embeds add site:fb.watch host:facebed.com upload:True
```

- TikTok: video links and short links (`vm.`, `vt.`, `/t/`), which cost one extra request to find their video. Profiles, live streams and photo posts get the link. TikTok's files want the cookies yt-dlp got while reading the post, so the bot sends them with the download, to TikTok's servers only, and never logs them. yt-dlp needs `curl_cffi` for TikTok: `requirements.txt` installs it (not under Elide, where TikTok videos get the link).
- Facebook: `/reel/<id>`, `/<page>/videos/<id>/`, posts by their id and share links (`/share/r/`, `/share/v/`, `/share/<code>/`, `fb.watch/<code>`). A share link costs one extra request to Facebook to find its video, without cookies, and only a page on `facebook.com` is followed.
- `facebook.com/watch/?v=<id>` keeps the video id in the query, which a rule drops unless `keep_query` is on. With it dropped, the link can't be fetched and its fixed link is dead; with it on, the rest of the query is kept too.
- `fb.watch` needs its own rule, and no fixer serves its paths, so its fallback link doesn't preview.

TikTok and Facebook turn away most cloud servers' addresses: on one, send the bot's traffic through a home connection first ([Going out through a home connection](#going-out-through-a-home-connection)).

#### The tracking sticker

For people who keep pasting links with the tracking junk still on, mods can pick one of the server's stickers with `/cia-admin embeds sticker`. When a fixed link had tracking junk (something after `?` that the fix faked), the bot replies with that sticker once the fix is out: to the repost in replace mode, to the original in reply mode. To keep it a joke rather than a nag, `chance:` sends it only some of the time (`chance:25` for 1 in 4), and `cooldown:` gives each person a break after getting it (`cooldown:1d`: at most once a day each; the bot forgets these when it restarts). Run the command with no options to turn the sticker off.

### Topics

A small language model, running on the bot's own server, can tell what a message is about. Messages never leave the server for it.

- **Keyword redaction.** With `/cia-admin set random_mode:keywords`, a randomly picked message loses its key word: the word closest in meaning to the whole message, everywhere it appears. Each next most important word goes too with the random word chance (8%). Filler like "lol", "the" or "tonight" is never the key word. A message with nothing but filler gets random words, as usual.
- **Topic tallies.** A tally can have a topic as well as, or instead of, words: `/cia-admin tally create name:pets reaction:🐾 topic:cat, dog, vet, hamster`. A message counts when it's close enough to one of the topic's examples. "the kitten won't stop biting me" (45%) and "my puppy ate my homework" (49%) count for pets though none of their words is listed, and "we're getting pizza tonight" (17%) doesn't. A tally that only reacts is a topic reaction: just ignore its leaderboard.
- **Tuning.** Every topic needs its threshold tuned. Start with the default 35%, then try messages with `/cia-admin tally test text:`: it shows their key words and how each topic scores them. Raise a tally's threshold if it counts things it shouldn't (`/cia-admin tally topic name:pets threshold:45`), and lower it, or add examples, if it misses things: "my goldfish died" only scores 21% until the examples include `fish`. Messages of one word aren't scored.
- **What to expect.** It's fuzzy: "I'm dying 💀" can score a little for health topics, and sarcasm, in-jokes and very new names ("elden ring" is fine, last month's game may not be) can be missed. It understands English only.
- **Running it.** The Docker image includes the model (about 90 MB) and the bot needs about 220 MB more memory, so the container's limit is 512 MB. On a Raspberry Pi, set `CIABOT_TOPICS=false` and `CIABOT_MEM_LIMIT=256m` in `.env` to leave it out. While the model loads, at startup, and when it's left out, keyword redaction picks random words and topic tallies count only their words. `/cia status` shows the model's state.

### Reactions to people

Mods can have the bot react to someone's messages some of the time: `/cia-admin reactions add user:@someone reaction:lib chance:20` gives that person 🇱🇮🇧 on one message in five. Each person can have several reactions, and a reaction can be typed like a tally's. Like tallies, this ignores the redaction settings but not the bypass prefix, and the reactions go on the censored copy when there is one. A message gets at most one spelled-out word, so when a tally already spells one (like 🇧🇦🇩), a person's spelled reaction is left out of that message rather than run into it; their emoji reactions still go on. New servers start with none; servers the bot already knew keep the old 🇱🇮🇧 joke as an ordinary rule.

### Leaving people out

Mods can leave a user, or everyone with a role, out of some of the bot's features: `/cia-admin exclude add who:@someone` leaves them out of everything, and `features:` picks one of `redaction`, `tallies`, `embeds`, `reactions` or `dossiers` (add again for more). Their messages are then never redacted, don't count for tallies, don't get embed fixes (or the tracking sticker), don't get reactions to people, or don't go into [dossiers](#dossiers), whatever else is set. While they're left out of tallies, leaderboards skip them; their counts are kept, so they're back once the exclusion goes. With a role, a server can let people opt out themselves through a role-picker bot.

### Dossiers

The agency can keep a file on each person who asks for one. It's off until a mod turns it on (`/cia-admin set dossiers:true`), and then each person decides for themselves: nobody has a file until they run `/cia dossier enlist`.

- **What's kept.** For each day: how many messages the person sent, at what hours (UTC), in which channels (a thread counts toward its channel), who they replied to, how many got redacted, and which interest each message was closest to. Never any message text. Days older than 90 are deleted.
- **Reading a file.** `/cia dossier view` shows your own; `agent:@someone` shows theirs, and `share:true` posts it in the channel. Anyone in the server can read an enlisted person's file, and enlisting says so, along with the fact that mods can move files to another bot account run for the server (see [Moving to another bot account](#moving-to-another-bot-account)).

  ```
  FILE #5678 — AGENT SMITH · Clearance: RESTRICTED
  • Interests: gaming 41% · programming 22% · food 9%
  • Activity: 1,204 messages in 90 days · most active 21:00–01:00 UTC · quietest 05:00–09:00 UTC
  • Channels: #general 61% · #memes 22% · #off-topic 9%
  • Known associates: @Mulder (48) · @Scully (31)
  • Redactions: 37 · top tally: js (19)
  Assessment: Subject exhibits nocturnal activity and a persistent interest in gaming. Frequent contact with @Mulder noted. Threat level: YELLOW
  ```

  The file is filled in from a template, with no language model unless the server [picks one](#written-by-a-model) for the assessment. Clearance goes from PROVISIONAL to RESTRICTED after 14 days enlisted and COMPARTMENTED after 60; the threat level comes from how many of the person's messages got redacted (none: GREEN, under 5%: YELLOW, under 15%: ORANGE, more: RED). The activity pattern needs at least 20 messages.
- **Interests.** The [topic model](#topics) compares each message with about 30 built-in interests (gaming, music, programming, politics, pets...) and counts it toward the closest, if it's at least 35% close. Messages of one word aren't scored. Mods can add up to 20 of the server's own with `/cia-admin dossiers add-interest text:` (a game's name, the server's own in-jokes); `/cia-admin dossiers interests` lists them all. Without the model, the file says interests aren't assessed.
- **Examples for an interest.** A name alone is hard to match: "Zelda" is closer to "gaming" than to most messages about Zelda. `add-interest text:Zelda examples:Hyrule, Link's sword, Breath of the Wild` gives the model up to 8 examples (comma-separated, up to 100 characters each) to compare messages with instead, and `/cia-admin dossiers examples interest:Zelda examples:` changes them later (no examples: back to the name). Only the server's own interests take examples.
- **A reaction per interest.** `/cia-admin dossiers reaction interest:pets reaction:🐾` has the bot react with 🐾 to the messages of enlisted people that count toward pets, built-in or the server's own interest alike; leaving `reaction:` out removes it. A reaction is typed like a tally's, so a word is spelled out (🇵🇦🇼), and a message still gets at most one spelled word: when a tally or a reaction to the person already spells one, the interest's is left out. These go on whatever `reactions` is set to.
- **Where they record.** `/cia-admin dossiers add-channel channel:#general` keeps dossiers to the channels listed (up to 50; a thread counts by its channel). `remove-channel` takes one off, and `channels` shows them. With none listed, every channel counts.
- **Leaving.** `/cia dossier forget` deletes the file and everything in it, and takes the person off the list. It works even while dossiers are off. Turning dossiers off stops recording and hides the files; they're kept, and still go after 90 days.
- **Opting out.** People [left out](#leaving-people-out) of dossiers can't enlist, and their files, if they had one, stop being recorded and shown. With a role, a server can keep dossiers away from everyone who picks it.

#### Written by a model

The assessment line can be written by a language model instead of the template, through [OpenRouter](https://openrouter.ai) (not in the spec yet, #160). It's off unless the bot's operator sets `CIABOT_OPENROUTER_KEY`. The operator pays OpenRouter for each assessment, and can limit which models mods may pick with `CIABOT_OPENROUTER_MODELS`.

- **Picking a model.** `/cia-admin dossiers model model:` suggests OpenRouter's models as you type; leaving `model:` out goes back to the template. `/cia status` shows which writes the assessments.
- **What the model gets.** Only the file's numbers: days enlisted, how many messages and how many a day, the shown interests with their shares, the activity pattern, how many channels and associates, how many redactions, and the top tally. Never message text, names, user IDs or channel IDs. OpenRouter and the model's provider see those numbers. The bot adds "Frequent contact with @… noted." itself, since the model never sees who.
- **What the file shows.** Everything but the assessment is still the template's, so the numbers are always exact. If the model is slow (over 20 seconds), fails, or answers with nothing, the file shows the template's assessment. The same numbers aren't sent twice: a file is only written again when it changes or the bot restarts.

### RAADS-R scores

Each person can keep their own RAADS-R total (a self-reported number from 0 to 240) in each server. `/cia raads set score:` saves it, replacing the one before; `/cia raads view` shows it; `/cia raads forget` deletes it. The bot asks none of the questionnaire's questions and says nothing about what a score means. `/cia raads take` links to a page where you can take it, if the bot's operator set one with `CIABOT_RAADS_URL`; your answers go to that site, never to the bot, and you save the total yourself with `set`.

- **Not private.** `/cia raads leaderboard` shows anyone in the server the top 10 saved scores, highest first, and `set` says so when it saves yours. Every saved score is on it, ones saved before the leaderboard existed included; there's no opting out. `forget` is the only way off.
- **Only yours to change.** The replies are visible only to you and ping nobody. Nobody else can change or delete your score, mods included: there's no way to name another person. A score belongs to one server, and the bot keeps no history of old ones.
- **What else holds them.** [Data files](#moving-to-another-bot-account) carry every saved score, so they move to another bot account. They never appear in logs, dossiers or tally leaderboards, and a settings file leaves them as they are.

### Importing emojis and stickers

Mods can copy the custom emojis and stickers of any message into the server, including ones from other servers that Nitro members post or react with. Right-click the message (long-press on a phone), then **Apps → Import emojis and stickers**. Or paste its link (**Copy Message Link** in its menu) into `/cia-admin emoji import message:`.

- **What it finds.** The custom emojis written in the message, then the ones it was reacted with, then its stickers. Each comes up once, and ones the server already has are left out. Plain emojis like 🙂 aren't custom, so they're skipped.
- **One or several.** When there's just one, it's added at once; `name:` gives it another name. When there are several, you pick which from a list (up to 25) and press **Import**.
- **Names.** Each keeps its name, unless the server already has an emoji (or sticker) called that: then it gets the first free number, like `cat_2`.
- **What can't be added.** Emojis over 256 KB are fetched again smaller, and refused if they still don't fit; stickers over 512 KB are refused. So are Discord's own animated Lottie stickers, which servers can't upload. When the server has no room left, the reply says so. The reply lists what was added and why anything wasn't, and the server's audit log names the mod who imported it.
- **Linked messages** must be in this server, in a channel you can read.

The bot needs the **Create Expressions** permission for this. A bot invited before it existed needs it added: open the [invite link](#setting-up-the-discord-bot-account) again, or give its role the permission.

## Commands

`/cia` is for everyone and `/cia-admin` is for mods (both can go by another name: see `CIABOT_COMMAND_NAME`). Mods are members with the **Manage Messages** permission. Server admins can hand `/cia-admin` to other roles or people in **Server Settings → Integrations**. Replies only you can see, except the leaderboard and dossiers you share, and they never ping anyone.

| Command | What it does |
| --- | --- |
| `/cia status` | `watching`, `paused until …`, or `off`; the chances, how many words and styles there are, the bypass prefix, how many tallies, embed-fix sites and reactions there are and whether each is on, the embeds mode, whether the tracking sticker is on and how often it's sent, where the bot works, whether dossiers are on and how many people enlisted, and how many users and roles are left out |
| `/cia help` | How to use the bot, and every command |
| `/cia leaderboard tally` | The top 10, under the tally's header, for everyone to see |
| `/cia dossier enlist\|forget\|view` | [Dossiers](#dossiers): `enlist` opens a file on you, `forget` deletes it, `view [agent:] [share:]` shows yours or someone's |
| `/cia raads set\|view\|forget\|take\|leaderboard` | [RAADS-R scores](#raads-r-scores): `set score:` saves yours (0 to 240), `view` shows it, `forget` deletes it, `take` links to a page where you can take the RAADS-R, `leaderboard` shows the server's top 10 scores. Only you see the replies |
| `/cia-admin pause duration:2h` | Pauses redaction in this server: `30m`, `1h30m`, `2d 12h`, `2w` (units `s`, `m`, `h`, `d`, `w`, up to 100 years) or `forever`. Tallies keep counting |
| `/cia-admin resume` | Ends a pause |
| `/cia-admin export [data:]` | This server's settings and tallies as a TOML file, to keep as a backup, edit, or load into another server. `data:true` adds a data file with everything the bot recorded: the pause, tally counts, RAADS-R scores and dossiers (see [Moving to another bot account](#moving-to-another-bot-account)) |
| `/cia-admin import file` | Loads a settings or data file from `export`. It shows what would change first, and nothing is saved until you press **Import**. See [Settings files](#settings-files) |
| `/cia-admin emoji import message: [name:]` | Adds the custom emojis and stickers of the linked message to this server; the message command **Apps → Import emojis and stickers** does the same for the message you use it on. See [Importing emojis and stickers](#importing-emojis-and-stickers) |
| `/cia-admin sync push` | Makes every bot this one [syncs with](#syncing-with-other-bots) exactly like this one: settings, tallies and everything recorded |
| `/cia-admin set` | Any of: `enabled` (redaction), `tallies`, `embeds`, `reactions`, `dossiers` (switches; turning one off keeps its settings and counts), `embeds_mode` (`replace` or `reply`, see [Embed fixes](#embed-fixes)), `bypass_prefix` (`off` turns it off), `base_chance`, `escalation`, `max_chance`, `random_chance`, `random_word_chance` (chances in %, the random ones to two decimals, like `0.5`), `random_mode` (`words` or `keywords`, see [Topics](#topics)). The reply shows each old and new value |
| `/cia-admin exclude add\|remove\|list` | Leave a user or role out of features (see [Leaving people out](#leaving-people-out)). `add who` leaves them out of everything, or of one feature with `features:`; `remove who` lets them back into everything, or into one feature. Up to 500 |
| `/cia-admin dossiers model [model]` | Has an OpenRouter model write files' assessments, or, with no model, goes back to the template. Needs `CIABOT_OPENROUTER_KEY`; see [Written by a model](#written-by-a-model) |
| `/cia-admin dossiers add-interest\|remove-interest\|examples\|reaction\|interests` | The server's own [dossier](#dossiers) interests, up to 20 of up to 40 characters, on top of the built-in ones (which can't be removed). `add-interest text: [examples:]` and `examples interest: [examples:]` set what the server's own are compared with; `reaction interest: [reaction:]` sets or removes the reaction for any interest; `remove-interest` also drops its examples and reaction. `interests` lists them all |
| `/cia-admin dossiers add-channel\|remove-channel\|channels` | The channels [dossiers](#dossiers) record in (up to 50). None listed: every channel |
| `/cia-admin reactions add\|remove\|list` | Reactions to people. `add user reaction` with an optional `chance` (1 to 100%, default 100) adds one, or changes its chance; `remove user` takes off one reaction, or all of theirs when you leave the reaction out. Up to 25 |
| `/cia-admin embeds add\|remove\|list` | Embed fixes. `add site:instagram.com host:kkinstagram.com` adds a site or changes its fixer (a pasted link works for `site`); optional `keep_query:true`, and `upload:true` or `upload:false` to post the [video](#videos) instead of the link (left out, an existing site keeps its setting and a new one is off). Up to 20 sites |
| `/cia-admin embeds sticker [sticker:] [chance:] [cooldown:]` | The sticker for links with tracking junk (see [Embed fixes](#embed-fixes)): one of the server's stickers, by name (autocompleted) or ID; `chance` in % (default 100); `cooldown` per person, like `1h` or `1d` (`off` for none). Options left out keep their values; no options at all turns the sticker off |
| `/cia-admin words add\|remove\|list` | One trigger word or phrase at a time; `match:substring` to match inside other words. Duplicates are refused whatever their case. Up to 1000 |
| `/cia-admin words add-bulk words` | Many at once, separated by commas: `nuke, dirty bomb, black site` (up to 6000 characters), all with the same `match`. Words already listed, repeated or too long are skipped, and once the list is full the rest are cut off at a whole word. The reply counts each and names the last word added, so you know where to pick up |
| `/cia-admin styles add\|remove\|list\|reset` | What redacted words are replaced with. The last style can't be removed |
| `/cia-admin channels allow\|deny\|clear\|list` | Redact only in the listed channels (`allow`) or everywhere but them (`deny`), one channel at a time. There's one list, so to switch between allow and deny, `clear` it first. `clear channel:` takes one off, `clear` alone empties it, and an empty list means everywhere. Threads follow their channel |
| `/cia-admin channels scope covers` | `redaction` (default): the list only limits redaction, and tallies, embed fixes and reactions work everywhere. `everything`: the bot does nothing at all outside the list |
| `/cia-admin tally create name reaction [words] [topic]` | Words separated by commas, a topic's examples separated by commas, or both. Optional: `match:substring`, `header`, `threshold` (for the topic, default 35%) |
| `/cia-admin tally topic name [examples] [threshold]` | Give a tally a topic, change it or its threshold, or remove it (no options) |
| `/cia-admin tally test text` | A message's key words, and how every topic scores it |
| `/cia-admin tally edit name` | Opens a form with the tally's words, reaction, header, cooldown and links setting, to change any of them at once (not in the spec yet, #162) |
| `/cia-admin tally edit-topic name` | Opens a form with the tally's topic examples and threshold, plus a message to try on them (not in the spec yet, #162) |
| `/cia-admin tally skip-urls name enabled` | Whether messages with a link count for the tally |
| `/cia-admin tally words-add\|words-remove\|reaction\|header\|cooldown` | Change one thing about a tally. `header` with no text clears it. `words-add` skips words the tally already has and says which. With a cooldown (`cooldown duration:1h`, up to `1w`; `off` for none), each person counts at most once per that long |
| `/cia-admin tally reset\|delete\|list` | Reset clears the counts and keeps the settings |
| `/cia-deploy status\|update\|hold\|resume\|rollback` | For the bot's owner, in the [release feed](#updates)'s server only: what's installed, install the newest release now, stop or restart updates, go back to the previous install |

Lists too long for one message come as an attached text file. Pausing or turning redaction off (`/cia-admin set enabled:False`) doesn't stop tallies, embed fixes or reactions; they have their own switches (`tallies`, `embeds`, `reactions`).

### Settings files

`/cia-admin export` sends a file like this (shortened, with comments added):

```toml
# CIABot settings for Spooks, exported 2026-12-11 17:20 UTC.
format = 1
enabled = true
base_chance = 20
random_chance = 50          # hundredths of a percent: 0.5%
bypass_prefix = ">>"
channel_mode = "all"
channels = []
tracking_sticker = 0        # 0: none
embed_fixes = [
    { site = "instagram.com", host = "kkinstagram.com", keep_query = false, upload = true },
]
reactions = []
exclusions = [{ role = 123456789012345678, features = ["tallies"] }]

[words]
word = ["nuke", "black site"]
substring = ["glow"]

[[tallies]]
name = "js"
reaction = "🇧🇦🇩"
header = "Biggest JS enjoyers"
cooldown = 0                # seconds
skip_urls = true
words = { substring = ["js"] }
```

The names and units are the spec's: chances in whole percents, random chances in hundredths of a percent, cooldowns in seconds, IDs as numbers. `/cia-admin import` reads it like this:

- A key you leave out keeps its current value, so a file with only `format = 1` and a `[words]` table replaces just the trigger words. A key that's there replaces that setting whole: all the trigger words, all the styles, all the tallies.
- Tallies are matched by name. A tally that's still there keeps its counts, even if its settings change; a tally left out of `tallies` is deleted with its counts. The preview says so before you press **Import**.
- Keys the bot doesn't know are ignored and listed, so a file from a newer or different version still loads.
- Channels and the tracking sticker are per server: ones the server doesn't have are left out, and the reply says so.
- Dossier channels the server doesn't have are left out the same way; if that empties the list, dossiers record everywhere, and the preview says so. Examples and reactions for interests the server won't have after the import are left out too.
- Any mistake in the file rejects all of it, and the reply lists every problem.
- A file can be at most 256 KB. Very large settings (hundreds of long trigger words, many tallies with many words) can export to more than that. `export` then says so: split the file into smaller ones, each with `format = 1` at the top, and import them one after another.

### Moving to another bot account

When someone else takes over running the bot for your server, the settings file isn't enough: it leaves out the pause and what the bot has recorded. The spec says a data file carries everything a feature saves for a server; no feature can keep its records out. `/cia-admin export data:true` also sends `cia-data.json`, which holds:

- **The pause**, if the bot is paused.
- **Every tally's counts**: who, how many, and when each person was last counted, so leaderboards and cooldowns carry over.
- **Every [RAADS-R score](#raads-r-scores)** saved in the server.
- **Dossiers**: who enlisted and when, and each day's totals still in the 90-day window. Enlisting tells people their file can move this way.

There's no option to leave any of it out. The file holds people's activity and scores, so only give it to whoever runs the bot for this server.

On the new bot, import the settings file first, then the data file, each with `/cia-admin import`. Importing the data file replaces only what it holds:

- **The pause** becomes the file's.
- **Each tally in the file** gets exactly the file's counts. The new bot's own counts for that tally are replaced, not added to, so importing the same file twice is harmless. A tally the server doesn't have is skipped and listed: that's why the settings go first. Tallies not in the file keep their counts.
- **Each person in the file** gets exactly their file from it. People not in it keep theirs, and a data file without dossiers leaves every file alone.
- **Each RAADS-R score in the file** replaces that person's. People not in it keep theirs, and a data file without `raads` leaves every score alone.

Like settings files, unknown keys are ignored and listed, and any mistake rejects the whole file. It can be up to 8 MB. Webhooks aren't moved: each bot account makes its own, and their tokens shouldn't travel. What only lives in memory (sticker cooldowns, permission warnings) starts fresh.

## Setting up the Discord bot account

1. Create an application and a bot in the [Discord Developer Portal](https://discord.com/developers/applications). Under **Bot**, copy the token (**Reset Token**) and turn on **Message Content Intent**. To [sync with other bots](#syncing-with-other-bots), turn on **Presence Intent** too.
2. Invite it to your server with this link, after putting your application ID in it:
   `https://discord.com/oauth2/authorize?client_id=YOUR_APPLICATION_ID&scope=bot+applications.commands&permissions=9071508155456`

   That asks for: View Channels, Send Messages, Send Messages in Threads, Read Message History, Manage Messages (to delete originals and hide broken link previews), Manage Webhooks (to repost as the author), Add Reactions, Use External Emojis, Embed Links (so embed fixes show a preview) and Create Expressions (to [import emojis and stickers](#importing-emojis-and-stickers)). A bot invited before embed fixes or emoji imports needs Embed Links or Create Expressions added: open the link again, or give its role the permission. It doesn't need Administrator. If the token ever leaked, an Administrator bot would hand over the whole server.

## Running it

The bot only makes outgoing connections, so the machine needs no open ports (other than SSH for you), domain name or static IP. It uses about 100 MB of RAM, or about 320 MB with the [topic model](#topics), and up to about 100 MB more for a moment while it uploads a [video](#videos), or about 170 MB while ffmpeg re-encodes one (`CIABOT_MEM_LIMIT=768m` with the topic model on a server at Boost Level 2). Its state is one SQLite file on a Docker volume.

### On a server: Oracle Cloud, a Raspberry Pi or any VPS

`deploy/setup-server.sh` (in this folder, `impl/python`) sets up a Linux machine, and it's safe to run again. It does these things:

- installs Docker and starts it at boot;
- adds a swap file on machines with under 2 GB of RAM;
- creates `.env` the first time, and later adds to it any setting that's new in `.env.template` (empty or at its default, with its comment; nothing you set changes);
- installs GitHub's signing key, so the checkout follows only what was merged on GitHub (see below);
- sets up the updater and installs the newest release, or builds your checkout (see [Updates](#updates));
- limits the bot's network access (see below);
- has systemd run the updater every hour, and whenever the bot asks.

```sh
git clone https://github.com/nullposters/ciabot.git ~/ciabot
~/ciabot/impl/python/deploy/setup-server.sh   # creates ~/ciabot/impl/python/.env, then stops
nano ~/ciabot/impl/python/.env                # fill it in: see "Environment variables"
~/ciabot/impl/python/deploy/setup-server.sh   # starts the bot
cd ~/ciabot/impl/python && docker compose logs -f
```

**Hardening.** The container runs as an unprivileged user on a read-only filesystem, with no Linux capabilities and capped memory and process counts. `deploy/egress-rules.sh` runs as the `ciabot-egress` service and lets the container reach the public internet and DNS, but not:

- private networks;
- other services on the machine;
- the cloud metadata service (169.254.169.254), which on a cloud VM can hand out instance details and credentials.

If bad code ever reached the bot, the worst it could do is misuse the Discord token: reset it in the Developer Portal and redeploy. The setup script checks that Discord stays reachable and turns the rules off again, with a warning, if it doesn't. Set `CIABOT_SKIP_EGRESS=1` to skip them altogether.

**A dev bot next to the real one.** Clone the repo a second time into another folder, for example `~/ciabot-dev`, and run its setup script. In that folder's `.env`, set:

- the dev bot's token;
- a checkout of the branch you're testing (`git clone -b <branch> ...`);
- `IS_PRODUCTION=false` and `DEBUG_CHANNEL_ID`;
- `COMPOSE_PROJECT_NAME=ciabot-dev`;
- `CIABOT_BRIDGE=br-ciabot-dev`;
- `CIABOT_UPDATES=build`, so it builds its branch rather than installing releases from `main`.

Each folder then gets its own containers, database and updater (`ciabot-update-ciabot-dev`).

**Backups.** Take a consistent copy while the bot runs, then copy it out:

```sh
docker compose exec ciabot python -c "import sqlite3; sqlite3.connect('/data/ciabot.db').backup(sqlite3.connect('/data/backup.db'))"
docker compose cp ciabot:/data/backup.db ./ciabot-backup.db
```

To restore: `docker compose stop`, then `docker compose cp ./ciabot-backup.db ciabot:/data/ciabot.db`, then `docker compose start`.

#### Updates

Each merge into `main` that changes the Python bot becomes a release: GitHub Actions builds the image for amd64 and arm64 (Oracle's Ampere VMs, a Raspberry Pi), pushes it to `ghcr.io/nullposters/ciabot-python`, and publishes a release `py-r<N>` that names it by digest ([python-release.yml](../../.github/workflows/python-release.yml)). The server installs releases with `deploy/updater.py`:

- **When.** systemd runs it every hour, and within seconds when the bot asks: a post naming a `py-r<N>` release in the repository's Discord feed (see below), or the owner's `/cia-deploy update`. Nothing connects in to the server; it asks GitHub.
- **Only what was built from `main`.** Before pulling an image, it checks the release's build provenance attestation: it must be signed, through Sigstore, for this repository's release workflow running on `main`. A release made by hand, an image pushed from anywhere else or a workflow run on another branch is refused. The server needs no GitHub token, and nothing is built on it.
- **Health check and rollback.** It backs up the database (to `before-attempt.db`, next to it), starts the new image and waits up to 3 minutes for its health check: the bot touches a file every 20 seconds while it's connected to Discord. If that doesn't pass, the previous image comes back, with the database from before if the new one changed its schema, and the release is skipped from then on. If it does, the backup becomes `before-update.db`, which a later rollback puts back, so a failed install never replaces it. When the backup couldn't be made, nothing is put back, and the rollback's message says so. With `CIABOT_ANNOUNCE_CHANNEL_ID` set, the bot that came back says so there. A Discord outage during an update looks the same, so `/cia-deploy update` installs a skipped release anyway.
- **By hand.** `deploy/update.sh status` shows what's installed and what happened last; `deploy/update.sh update`, `rollback`, `hold` and `resume` do what `/cia-deploy` does. The log is in `journalctl -u ciabot-update-ciabot`.
- **Building here instead.** The released image has the topic model and ffmpeg. With `CIABOT_TOPICS=false` or `CIABOT_FFMPEG=false` (a Raspberry Pi with little memory), or with `CIABOT_UPDATES=build`, the updater builds your checkout whenever `impl/python` changes, as it did before releases, with the same health check and rollback. `CIABOT_UPDATES=off` installs nothing.
- **The checkout** (the deploy scripts and the compose file, and the code in build mode) still follows its branch, checked as described under "Only what GitHub merged" below. `docker compose` commands typed in the folder run the installed image: `setup-server.sh` adds `.deploy/compose.yml` to `COMPOSE_FILE` in `.env`.

**The release feed and `/cia-deploy`.** Set `CIABOT_DEPLOY_FEED` to the channel where the repository's feed posts new releases, and `CIABOT_DEPLOY_FEED_AUTHOR` to the ID of the webhook or bot that posts them (in **Server Settings → Integrations → Webhooks**, or right-click the poster with Developer Mode on). The bot needs View Channel and Read Message History there. A post by that poster naming a `py-r<N>` release has the updater check at once; everything else there is ignored. The post is only a nudge: what gets installed is still checked as above. In that server, the bot's owner (or the team that owns its app) also gets `/cia-deploy`:

- `status`: what's running, what ran before, when the updater last checked and what it did;
- `update`: install the newest release now, even one that was rolled back;
- `hold` and `resume`: stop installing anything, and start again;
- `rollback`: go back to the previous install, and skip the current one from then on.

**Moving a server to release updates.** Run `git pull` in the checkout, then `deploy/setup-server.sh`. It adds the new settings to `.env` and makes `.deploy`, which holds the updater's state, its Python environment (with `sigstore`) and the folder the bot leaves its requests in. Then it installs the newest release, keeping the image you ran before for a rollback, and replaces the old cron job with the `ciabot-update-ciabot` timer.

**Only what GitHub merged.** Every pull request merged on GitHub becomes a commit that GitHub signs with its own key; a commit pushed straight to the branch from anywhere else isn't signed by it. Before moving the checkout, the updater checks that every new commit on the branch's first-parent history (the merges, not the commits inside each pull request) carries GitHub's signature, and deploys nothing otherwise. So stolen push access, or a branch rule left off, can't get code onto the server without going through a pull request on GitHub.

- `setup-server.sh` installs the key with `deploy/signatures.sh install`: it downloads [github.com/web-flow.gpg](https://github.com/web-flow.gpg) and keeps it only if it's the key pinned in the script (`968479A1AFF927E37D1A566BB5690EEEBB952194`, GitHub's since January 2024). It lives in `~/.config/ciabot/github-gnupg`, outside the checkout, so no commit can swap it. Set `CIABOT_SKIP_SIGNATURES=1` to leave this out; without the key, updates aren't checked.
- On a server set up before this, run `deploy/setup-server.sh` again (or just `deploy/signatures.sh install`).
- `deploy/signatures.sh status` says whether updates are checked and whether the checked-out commit is signed.
- A refused commit is logged once in the updater's log (`journalctl -u ciabot-update-ciabot`), naming it, and the checkout stays where it was. Look at it with `git show <commit>`. If it's fine, take it by hand with `git merge --ff-only '@{upstream}'`; in build mode the next run builds it. Commits after it are checked as usual.
- **Trusting a maintainer.** A maintainer who pushes straight to the branch signs with their own key, not GitHub's, so their commit stops updates. To deploy their commits too, add their key: `deploy/signatures.sh trust <fingerprint> https://github.com/<their GitHub name>.gpg`. The fingerprint is the full 40 characters; for a commit they signed, `git verify-commit --raw <commit> 2>&1 | awk '$2 ~ /^(ERR|VALID)SIG$/ {print $NF}'` shows it, and the key must be in the file. It's kept in `~/.config/ciabot/github-gnupg.trusted`, next to GitHub's key, so a commit can't add one. `deploy/signatures.sh status` lists them, `deploy/signatures.sh untrust <fingerprint>` removes one, and the build announcement says when a maintainer's key, not GitHub, signed the build. This gives up some of the protection above: anyone who gets that person's signing key can put code on the server without a pull request.
- If GitHub ever changes its key, updates stop the same way. Check the new key against GitHub's announcement, put its fingerprint in `deploy/signatures.sh`, and run `deploy/signatures.sh install` again. To approve each build by hand instead, set `CIABOT_UPDATES=build` and pin a commit with `git checkout <commit>`: the updater doesn't move a detached checkout, and builds what's checked out when it changes, so `git checkout <newer commit> && deploy/update.sh` updates.

**Announcing updates.** Set `CIABOT_ANNOUNCE_CHANNEL_ID` to a channel's ID, and the first time the bot comes up on a new build it posts there once, without pinging anyone:

- the build: the newest commit that changed `impl/python`, linked;
- the build it last announced;
- the pull requests merged into `impl/python` in between, each linked with its title (as many as fit in one message, then a link to the whole comparison on GitHub);
- whether GitHub, or a maintainer's key the server trusts, signed the build, when the server has GitHub's key (see above);
- when it came up.

Restarts on the same build post nothing, and neither do merges that don't touch `impl/python`. The last build announced is kept in `announced-version` next to the database, written only once the post is up: if the post fails, the bot logs why and tries again at its next start. The bot needs View Channel and Send Messages in that channel. The history comes from the checkout the image was built from: `deploy/build-info.sh` writes it into the image before each build (the release workflow runs it, and so does the updater in build mode), and an image built without it runs as usual and doesn't announce. After a [rollback](#updates), the bot that came back also posts once, saying from what and why. `docker compose exec ciabot python -m ciabot build` shows the build and the message the bot would post for it. The Go version announces its releases the same way.

#### Oracle Cloud notes

- **Shape.** Either Always Free shape works: `VM.Standard.A1.Flex` (ARM; 1 OCPU and 6 GB is plenty) or `VM.Standard.E2.1.Micro` (x86, 1 GB). If A1 says it's out of capacity, try another availability domain or use the Micro.
- **Image.** Use **Canonical Ubuntu 24.04**. Docker's install script doesn't support Oracle Linux. The login user is `ubuntu`: `ssh ubuntu@<public IP>`.
- **Networking.** Leave the default security list as it is (SSH only). The bot needs no inbound rules.
- **Idle reclamation.** At the time of writing, Oracle can reclaim Always Free instances that sit nearly idle for a week, and a Discord bot is nearly idle. Upgrading the account to Pay As You Go removes that risk, and Always Free resources stay free. Check Oracle's current policy.

#### Raspberry Pi notes

You need a Pi 3, 4, 5 or Zero 2 W running the **64-bit** Raspberry Pi OS (Lite is enough). The steps are the same as for Oracle Cloud.

#### Going out through a home connection

TikTok, Facebook and at times Instagram turn away datacenter addresses like Oracle's, so [video uploads](#videos) from a cloud server mostly fall back to links. `deploy/exit-node.sh` sends the server's traffic out through a [Tailscale](https://tailscale.com) exit node at home instead, such as a Raspberry Pi, so sites see a home address. While the exit node can't get traffic out (the Pi or the home connection is down), the server goes out directly, as it does without it, and it switches back once the exit node works again: a check every 20 seconds, direct after about a minute of failures, then tries again after 1, 2, 4… minutes (at most 30). The check is that Discord's API answers (`CIABOT_EXIT_CHECK_URL` in the service's environment picks another address): a home connection can reach some sites and not Discord, and the bot needs Discord. The bot sees a switch as a Discord reconnect; a video it was fetching gets its link.

Replies from the server's own address (so SSH to its public address keeps working), its subnet and link-local addresses (Oracle's DNS, NTP and metadata service) always go out directly.

1. **On the Pi**, [install Tailscale](https://tailscale.com/download/linux) and make it an exit node:

   ```sh
   curl -fsSL https://tailscale.com/install.sh | sh
   printf 'net.ipv4.ip_forward = 1\nnet.ipv6.conf.all.forwarding = 1\n' | sudo tee /etc/sysctl.d/99-tailscale.conf
   sudo sysctl -p /etc/sysctl.d/99-tailscale.conf
   sudo tailscale up                         # logs in, if it isn't on the tailnet yet
   sudo tailscale set --advertise-exit-node
   ```

   Then approve it in the [admin console](https://login.tailscale.com/admin/machines): the Pi's **⋯** menu, **Edit route settings**, **Use as exit node**.
2. **On the server**, install Tailscale and log in to the same tailnet. `--accept-dns=false` keeps its DNS as it is:

   ```sh
   curl -fsSL https://tailscale.com/install.sh | sh
   sudo tailscale up --accept-dns=false
   ```

   In the admin console, turn off **key expiry** for the server, or it drops off the tailnet (and goes out directly) every few months until you log in again.
3. **Turn it on** from the repository on the server, with the Pi's Tailscale address (`tailscale ip -4` on the Pi) or name:

   ```sh
   sudo deploy/exit-node.sh install 100.x.y.z
   ```

   It switches, shows the address sites now see, and asks you to press Enter. If switching cut off your SSH session, you can't, and in 2 minutes it turns itself off again.

`sudo ciabot-exit-node status` shows where traffic goes and the address sites see; `journalctl -u ciabot-exit-node` shows each switch. `sudo systemctl stop ciabot-exit-node` goes back to direct until the next reboot, and `sudo ciabot-exit-node uninstall` removes it.

- Every video then comes down your home connection's download and goes up its upload: 20 MB takes about 16 seconds at 10 Mbit/s up. Everything else the server does goes that way too: Discord, updates, Docker builds.
- With Tailscale's default policy, every device in the tailnet can reach every other. To keep the server to the exit node alone, [tag it](https://tailscale.com/kb/1068/tags) and allow that tag only `autogroup:internet`. With a policy of your own, the server needs `autogroup:internet` to use an exit node at all.
- If the Pi also runs the bot, nothing changes there: its egress rules only cover the bot's containers.
- IPv4 only, like Oracle's networks unless you add IPv6 to them.

### On your own computer, for development

The same bot also runs on Elide. For the mise setup and Elide test commands, see [impl/elide](../elide/README.md).
The Elide checks in CI are advisory: they never block a PR, and code that works on CPython but
fails on Elide is reported to [Elide](https://github.com/elide-dev/elide/issues), not worked around
here.

```sh
python -m venv .venv && . .venv/bin/activate
pip install -r requirements-dev.txt
pip install -r requirements-topics.txt   # optional: the topic model, downloaded on first start
python -m ciabot          # reads .env; the database goes to data/ciabot.db

pytest                    # tests
ruff check . && ruff format .
ty check ciabot           # types
```

You can also run `docker compose up --build`, which builds the image from your checkout. Use a separate test bot and a test server for development.

#### Mutation testing

Passing tests only show the code does what they check. [mutmut](https://github.com/boxed/mutmut)
checks the tests in turn: it makes one small change to the code at a time (`>=` to `>`, `+ 1` to
`+ 2`, a string emptied) and runs the tests that cover it. A change the tests still pass with is a
*survivor*: a test is missing, or the change makes no difference.

```sh
python tools/mutation.py                      # the functions your branch changed since origin/main
python tools/mutation.py matching redaction   # whole modules
python tools/mutation.py deploy.updater       # the server's updater, named in full
python tools/mutation.py --all                # everything: about 14,800 changes, hours
```

It shows each survivor's change and exits 1 if there are any. For each one, add a test that fails
with the change. If the change can't make a difference, first see whether the code can be written
so it isn't there (a condition that can never be true, a default that's normalized away); if not,
say why in a comment and end the line with `# pragma: no mutate`. A mutant that times out or
crashes counts as caught, and `tests/conftest.py` caps each worker's memory, so one that loops
while allocating fails instead of exhausting the machine. `ciabot/tool_limits.py` isn't mutated: it
runs as its own process, in an isolated Python that can't load a mutant, and its tests run it that way.

CI runs it on every pull request that changes the bot's code or `deploy/updater.py`, for the
functions the pull request changes, and fails on any survivor. Only survivors in the innermost function around a change count:
a slash command defined inside `register_commands` is judged on its own, not with every other command
in it. `tests/test_updater.py` loads the updater as `deploy.updater`, the name mutmut gives it, so
mutmut runs its tests against the updater's changes. mutmut works on a copy of this folder in `mutants/`
(gitignored); `python -m mutmut browse` explores the last run's results.

### Several bots in one server

Each copy needs its own Discord application and token, its own `CIABOT_COMMAND_NAME` (say `/cia` and `/nsa`), and its own database: on the same machine, a different `COMPOSE_PROJECT_NAME` and `CIABOT_BRIDGE` in its `.env`. The bots ignore each other's messages, but each one acts on everyone else's, so split the work between them so nothing happens twice:

- **By feature:** `/nsa-admin set enabled:False tallies:False` leaves `/nsa` only fixing embeds (add `reactions:False` too if both have reactions), and `/cia-admin set embeds:False` leaves those to it.
- **By channel:** give each its own channels with `channels allow` or `channels deny`, and `channels scope covers:everything` so the list covers tallies, embed fixes and reactions too.
- **A test bot:** `IS_PRODUCTION=false` and `DEBUG_CHANNEL_ID` keep it in one channel; set the same `DEBUG_CHANNEL_ID` on the real bot and it stays out of that channel.

Splitting work by feature or channel changes settings, so it doesn't work between bots that [sync](#syncing-with-other-bots): their settings are kept the same.

### Syncing with other bots

When bots run by different people share a server, they can keep everything they save for it the same: the settings and tallies, the pause, tally counts, dossiers and RAADS-R scores (spec section 13, not in the spec's other implementations yet, #193). Each bot posts its changes in a private channel of that server as small `sync.json` files, and applies the ones from the bots it's told to trust. Only that one server is synced; the bot's other servers stay its own.

1. Make a text channel that `@everyone` can't see, and give every bot View Channel, Send Messages, Attach Files and Read Message History there. The bot checks this when it starts, and doesn't sync if anyone else can read the channel: the files carry dossiers and scores.
2. On every bot, set `CIABOT_SYNC_CHANNEL` to the channel's ID and `CIABOT_SYNC_PEERS` to the user IDs of all the other bots (every bot must list every other one), turn on **Presence Intent** in the Developer Portal next to Message Content Intent, and restart it.
3. On the bot whose records should win, run `/cia-admin sync push` once. Every bot, that one included, becomes exactly like it. Run it again whenever the bots have drifted apart.

From then on:

- **One bot acts on each message.** For every message in the synced server, the bots that show as online pick one of themselves by a hash of the message ID, the same pick on every bot. That bot does everything: the cover-up, tallies and their reactions, embed fixes, reactions to people and the dossier. The others leave the message alone and get its counts from that bot's sync messages. When a bot goes offline, the others take over its share. Commands aren't messages: each bot answers its own.
- **A bot that only keeps the records.** Set `CIABOT_SYNC_ACT=false` and the bot never acts on the synced server's messages. It shows as Idle, so the others don't count on it, and keeps syncing.
- **Without Presence Intent** the bot can't see whether the others are online. It says so in its log when it starts, keeps syncing, and acts on every message, so messages are acted on twice until it's turned on.
- **Messages are counted once.** A message already counted by another bot isn't counted again, even when two bots acted on it while one was coming online. A bot that was down catches up when it starts, from the sync channel's history, and gets the counts of the messages it missed from the others.
- **The newest change wins.** A setting, a pause, a person's RAADS-R score or dossier changed on two bots at once ends up the same on both: whichever change reached the channel last.
- **The bots end up the same, whatever order things happen in.** A bot's records are what the sync channel says, as far as it has read, with its own changes that haven't come back through the channel yet on top. So a tally reset, a data import or a push read late doesn't wipe out a message counted since, and a message counted just after a reset counts once (#255). A bot's own message that hasn't come back after 30 minutes stops holding back the others' changes, with a warning in its log.
- **One known gap:** two admins making and deleting the same tally through different bots within a few seconds of each other, while it's counting, can leave its counts different on the bots. `/cia-admin sync push` puts that right.
- **Changes go out within a few seconds**, gathered into one message. If the channel can't be written to, they're kept and tried again.
- **Nothing else is moved:** each bot keeps its own webhooks, and what it only keeps in memory.

### Keeping yt-dlp current

Dependabot checks the Python packages daily. When CI passes on its pull request for a newer yt-dlp, `.github/workflows/yt-dlp-automerge.yml` merges it, and the merge publishes a release. It merges only Dependabot's own pull request, with Dependabot's signed commits, at the head CI ran on, that changes nothing but the `yt-dlp==` line of `requirements.txt` to a newer version, after both CI python jobs passed (`tools/yt_dlp_automerge.py`). Other updates wait for a person.

`main` needs a code owner's review, so the merge is made as a GitHub App that may bypass it. Its token is made fresh in each run and lasts an hour, so nothing needs renewing. To set it up, as a repository admin:

1. Create a GitHub App (Settings → Developer settings → GitHub Apps → New GitHub App), named for example "ciabot automerge". Any homepage URL will do; turn the webhook off. Repository permissions: Contents and Pull requests, read and write. Only on this account.
2. Install it on this repository only (the app's page → Install App).
3. Generate a private key on the app's page, and note its Client ID.
4. In this repository's Settings → Environments, create `automerge`, with deployment branches limited to `main`. Add the variable `AUTOMERGE_CLIENT_ID` (the Client ID) and the secret `AUTOMERGE_APP_KEY` (the whole `.pem` file).
5. Let the app bypass the review: add it to the bypass list of `main`'s ruleset (Settings → Rules → Rulesets), and under the branch protection rule for `main`, to "Allow specified actors to bypass required pull requests".

Until it's set up, a passing update gets a warning in the workflow run and stays open.

## Environment variables

| Variable | Required | Meaning |
| --- | --- | --- |
| `CIABOT_TOKEN` | yes | The bot account's token (`DISCORD_TOKEN` also works) |
| `CIABOT_GUILD_ID` | no | One server's ID, so slash commands appear there at once instead of within an hour (`CIABOT_DEV_GUILD_ID` also works). The bot must be in that server, invited with the `applications.commands` scope; if it isn't, the bot logs an error and runs without slash commands. Without this variable, the bot removes server-only commands left over from using it, so none show twice |
| `CIABOT_COMMAND_NAME` | no | The name of the bot's commands: `nsa` gives `/nsa` and `/nsa-admin` instead of `/cia` and `/cia-admin`. Up to 26 of `a-z`, `0-9`, `-`, `_`. The old commands are replaced on the next start (globally that can take up to an hour). Custom permissions set on the old `/cia-admin` in Server Settings → Integrations don't carry over |
| `IS_PRODUCTION` | no | `true` (default) or `false` |
| `DEBUG_CHANNEL_ID` | when `IS_PRODUCTION=false` | The only channel a test bot acts in. Set on the real bot too, it leaves that channel alone, so a test bot can have it to itself |
| `LOG_DESTINATION`, `LOG_PORT` | no | A syslog server (for example Papertrail) to send logs to, as well as stdout |
| `COMPOSE_PROJECT_NAME` | no | `ciabot` by default; only change it for a second copy of the bot on the same machine |
| `CIABOT_BRIDGE` | no | The Docker bridge name; only change it for a second copy of the bot on the same machine |
| `CIABOT_DB` | no | Where the database lives; the Docker image sets `/data/ciabot.db` |
| `CIABOT_TOPICS` | no | `true` (default) builds the [topic model](#topics) into the Docker image; `false` leaves it out |
| `CIABOT_FFMPEG` | no | `true` (default) installs ffmpeg in the Docker image, so a [video](#videos) too big to upload whole, or not H.264, can be uploaded as a smaller version or re-encoded; `false` leaves it out for a smaller image, and those videos get the link |
| `CIABOT_YTDLP` | no | Path to yt-dlp for [video uploads](#videos), or `off` to post links only. Default: `yt-dlp` next to Python (in a virtualenv), then on `PATH`. `requirements.txt` installs it |
| `CIABOT_MEM_LIMIT` | no | The container's memory limit: `512m` by default, `256m` is enough with `CIABOT_TOPICS=false`. A [video](#videos) re-encode takes about 170 MB more for a moment: `384m` without the topic model, `768m` with it, leaves room for one on a server at Boost Level 2 |
| `CIABOT_TOPIC_MODEL` | no | `off` turns the topic model off. Otherwise a [fastembed](https://github.com/qdrant/fastembed) model name; the default, `sentence-transformers/all-MiniLM-L6-v2`, is built into the image |
| `CIABOT_OPENROUTER_KEY` | no | An [OpenRouter](https://openrouter.ai) key, so mods can have a model [write dossier assessments](#written-by-a-model). Off when unset. OpenRouter bills it for every assessment written |
| `CIABOT_OPENROUTER_MODELS` | no | The OpenRouter models mods may pick, separated by commas, like `meta-llama/llama-3.3-70b-instruct,mistralai/mistral-small-3.2-24b-instruct`. Empty: any model OpenRouter lists |
| `CIABOT_ANNOUNCE_CHANNEL_ID` | no | A channel ID: when the bot comes up on a new build, it [posts there once](#on-a-server-oracle-cloud-a-raspberry-pi-or-any-vps) with the commit and the pull requests merged since the last build it announced. The bot needs View Channel and Send Messages there |
| `CIABOT_RAADS_URL` | no | An `https://` page where people can take the RAADS-R; [`/cia raads take`](#raads-r-scores) links to it. Empty: no link. |
| `CIABOT_SYNC_CHANNEL` | no | The ID of the private channel to [sync with other bots](#syncing-with-other-bots) through. Set it together with `CIABOT_SYNC_PEERS`, or neither |
| `CIABOT_SYNC_PEERS` | no | The other bots' user IDs, separated by commas (up to 25). Only their sync messages, and this bot's own, are applied |
| `CIABOT_UPDATES` | no | On a server set up with `deploy/setup-server.sh`: `release` (the default) installs [each release](#updates); `build` builds the checkout when it changes (the default with `CIABOT_TOPICS=false` or `CIABOT_FFMPEG=false`); `off` installs nothing |
| `CIABOT_DEPLOY_FEED`, `CIABOT_DEPLOY_FEED_AUTHOR` | no | Both or neither: the channel where the repository's feed posts releases, and the ID of the webhook or bot that posts them. A [release posted there](#updates) gets installed at once, and the owner gets `/cia-deploy` in that server |
| `CIABOT_SYNC_ROLE_GUILD` | no | Expected server ID for the opt-in [role handshake](../../spec/SPEC.md#137-role-handshake-startup-proof-of-concept). Set with `CIABOT_SYNC_ROLES`. |
| `CIABOT_SYNC_ROLE_PEERS` | no | Role-only trusted bot IDs. Defaults to `CIABOT_SYNC_PEERS` when omitted. Set this separately to observe peers that do not participate in state sync. |
| `CIABOT_SYNC_ROLES` | no | Comma-separated claims (`dossiers`, `video`), or `none` to observe. Startup logs show role ownership. This does not change which bot acts. |
| `CIABOT_SYNC_ACT` | no | `false` keeps this bot from ever acting on messages in the [synced server](#syncing-with-other-bots), leaving them to the others; it shows as Idle. Default `true` |
| `CIABOT_MODEL_DIR` | no | Where the model's files are kept; the image sets `/app/models`, and outside Docker it's `data/models` |

To copy a user, server or channel ID, turn on **Developer Mode** in Discord (User Settings, then Advanced), then right-click it and choose **Copy ID**.

## Spec gaps

Matching, URL detection, which messages are looked at, chances, draw order, the censored text,
random redaction, the replay text, tally counting and reactions, embed fixes, reactions to people,
the feature switches, the channel scope, the command layout, bulk trigger words, settings files,
exclusions, dossiers, topics, RAADS-R scores and sync (spec sections 2, 3, 4, 5.3, 5.4, 5.5, 6, 8, 9, 10, 11, 12 and 13) follow the spec exactly and pass every shared case. Where this bot differs from
[SPEC.md](../../spec/SPEC.md):

**Ahead of the mainline.** [Topics](#topics) (spec section 11: keyword redaction, `random_mode`, topic tallies and `/cia-admin tally topic|test`) are planned in the spec but not built in Go yet (#156). Until they are, [settings files](#settings-files) write `random_mode`, and a tally's `topic` and `topic_threshold`, only when they're set, so exports still load there (spec 2.3 allows this).

**Ahead of the mainline.** [Dossiers](#dossiers) as spec section 10 describes them are planned in the spec but not built in Go yet (#146). Go has dossiers of its own (#179, #180) that work differently and aren't in the spec: mods turn them on for everyone in the server at once, and there's no enlisting or leaving by yourself. Three of its ideas are in section 10 now: several examples per interest, a reaction per interest, and a list of channels to record in. The two don't share files or settings. Until Go builds section 10, settings files write `dossiers_enabled`, `dossier_interests`, `dossier_examples`, `dossier_reactions` and `dossier_channels` only when they're set, and an exclusion from everything without its `features` (spec 2.3 allows this), so implementations without dossiers read the file the same way. Go ignores and lists the keys it doesn't have yet, like `exclusions` and `dossiers`.

**Ahead of the mainline.** [Sync](#syncing-with-other-bots) (spec section 13) is planned in the spec but not built in Go or Swift yet (#193), so only bots running this one can sync with each other for now.

**Ahead of the mainline.** [Importing emojis and stickers](#importing-emojis-and-stickers) (spec section 6.3) is planned in the spec but not built in Go or Swift yet (#268).

**Ahead of the mainline.** [RAADS-R scores](#raads-r-scores) (spec section 12) are planned in the spec but not built in Go yet (#181). Data files from this bot hold them under `raads`; the Go bot ignores that key and lists it, so it gets everything else.

**Not in the spec yet.** [`/cia-admin tally edit` and `edit-topic`](#tallies), forms for changing a tally's settings at once (#162).

**Not in the spec.** [Release updates](#updates): the health check, the release feed and `/cia-deploy` are about how this bot is run, which the spec leaves to each implementation. The Go version has [its own signed pull deploy](../go/deploy/PULL-DEPLOY.md).

**Not in the spec yet.** [Dossier assessments written by a model](#written-by-a-model) (`/cia-admin dossiers model`, `CIABOT_OPENROUTER_KEY`) are an experiment (#160). In [settings files](#settings-files), its key, `dossier_model`, is written only when a model is picked, and other implementations ignore it.

**On purpose.** This is a feature of this bot, and staying:

- **Posting as itself.** Without Manage Webhooks, the bot posts the censored copy itself, naming the
  author and replying where the original replied, instead of leaving the message alone (spec 4.5).
  Embed fixes in replace mode don't do this: without a webhook, they reply instead, as the spec
  says.

**Small differences:**

| Spec | This bot |
| --- | --- |
| 2.1: the token is `DISCORD_TOKEN`; `CIABOT_DB` defaults to `$STATE_DIRECTORY/ciabot.db` or `./ciabot.db` | Also reads `CIABOT_TOKEN`; the database defaults to `data/ciabot.db`. Extra variables: `IS_PRODUCTION`, `DEBUG_CHANNEL_ID`, `LOG_DESTINATION`, `LOG_PORT`, `CIABOT_ANNOUNCE_CHANNEL_ID` |
| 6: the commands in the table | Extra commands: `/cia help` and `/cia-admin styles reset`; `/cia status` also shows the embeds mode, whether the tracking sticker is on and the channel list; a tally reaction can be typed as a plain word (`bad` for 🇧🇦🇩) |
| 9.1: a server starts with no reaction rules | Servers this bot stored before reactions to people existed start with the 🇱🇮🇧 rule it used to have built in, so nothing changes for them |

## ɴᴜʟʟposting

If you've somehow stumbled across this bot outside our little developer community, join us on [Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting) or on our [Discord server](https://discord.gg/nullclub).

## License

This code is open sourced under the [MIT license](LICENSE).
