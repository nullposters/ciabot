# CIABot rewrite plan

Status: approved direction (Go rewrite, same repo). Each milestone below becomes one GitHub issue
on nullposters/ciabot and goes through code-factory (issue → PR).

> The repo is now a multi-implementation monorepo (see [CONTRIBUTING.md](../CONTRIBUTING.md)).
> This plan covers the mainline Go implementation in `impl/go/`; paths below are relative to the repo root.

## Goal

Same joke, done properly. The bot watches for trigger words, and every so often "the government"
deletes your message and replays a censored copy of it under your own name and avatar. Plus
per-word reaction tallies with leaderboards. Tiny, configurable per server, easy to pause, and
cheap enough to run on any small always-on Linux machine.

## Stack

**Go + [disgo](https://github.com/disgoorg/disgo) + pure-Go SQLite (`modernc.org/sqlite`).**

| Option | Idle RAM (rough) | Ship to server | Notes |
|---|---|---|---|
| .NET 8/10 + Discord.Net | ~60–90 MB | install runtime | What exists. Discord.Net isn't NativeAOT-friendly. |
| Node + discord.js | ~70–110 MB | install Node | Not slimmer than .NET. |
| **Go + disgo** | **~15–25 MB** | **one static binary** | Cross-compiles from Windows with `GOOS=linux`. |
| Rust + twilight | ~5–12 MB | one binary | Smallest; heavier toolchain, Windows→Linux cross-compile needs extra tooling. |

RAM figures are estimates. Go wins on one file to copy, no runtime to install on the server,
nothing compiled on the server.

Reading messages needs Discord's **gateway** (websocket events), not just REST, hence a library.
disgo is actively maintained (release Nov 2026); discordgo's last release was May 2025.

Toolchain: current stable Go.

## Feature 1: Redaction ("the cover-up")

### Flow
1. A user posts a message.
2. The bot finds trigger words in it (per-server list, e.g. `terrorist`, `bomb`). No trigger words → nothing.
3. For each trigger word occurrence, in order, roll a chance. Each later trigger word in the same
   message is more likely to be redacted than the one before (see Chances). Not every trigger word
   is redacted; zero redactions is a normal outcome.
4. If at least one word was redacted, build the censored text: each redacted word replaced by a
   style picked at random from the server's list, wrapped in backticks, e.g. `` `[REDACTED]` ``,
   `` `[MESSAGE SCRUBBED BY THE CCP]` ``.
5. Delete the original message.
6. Replay the censored text through a channel webhook using the author's server nickname and
   avatar. Mentions disabled (`allowed_mentions: none`) so the replay pings nobody.

Only trigger words get redacted. The old bot also redacted random non-trigger words; that's dropped.

### Chances (per server, tunable)
- `base_chance`: chance the first trigger word in a message is redacted. Default **20%**.
- `escalation`: added for each further trigger word in the same message. Default **+15 points**.
  Word *n* (0-based) has chance `min(base_chance + n × escalation, max_chance)`.
- `max_chance`: ceiling, default 90%.

Example with defaults, message with 3 trigger words: 20%, 35%, 50%.

### Skips
Never redact: bot/webhook messages, messages starting with the bypass prefix (`>>`), messages with
attachments (deleting would lose the file), words inside code blocks/inline code, URLs, mentions,
custom emoji. Channels can be allow- or deny-listed. Nothing happens while paused.

Matching is case-insensitive. Each word has a match mode:
- `word` (default): whole word only; punctuation around it doesn't stop a match (`bomb!` matches
  `bomb`, `bombastic` doesn't). Multi-word triggers (`dirty bomb`) are supported.
- `substring`: matches anywhere, inside other words too. Opt-in per word, e.g. for jokes like "js".

### Default redaction styles
`[REDACTED]`, `[REDACTED BY CIA]`, `[REDACTED BY FBI]`, `[REDACTED BY NSA]`, `[REDACTED BY MI6]`,
`[REDACTED BY KGB]`, `[EXPUNGED]`, `[CLASSIFIED]`, `[DATA EXPUNGED]`, `[MESSAGE SCRUBBED BY THE CCP]`,
`[BLOCKED BY CIA]`, `[REMOVED FOR NATIONAL SECURITY]`, `[THIS WORD DOES NOT EXIST]`, `████████`, `********`.
Editable per server.

### Webhooks
The bot creates one webhook per channel on first use (named "CIABot") and reuses it; IDs cached in
SQLite. Webhook messages can't be replies; if the original was a reply, the replay starts with a
quote line linking the replied-to message.

## Feature 2: Tallies and leaderboards

A **tally** is a named counter with its own words, reaction and leaderboard. Example `dotnet`:
words `.net`, `dotnet`; reaction a custom `:dotnet:` emoji.

Flow: a message contains any of a tally's words → the bot reacts on it with the tally's emoji,
adds 1 to the author's count for that tally (once per message, however many times the word appears).
Tallies work independently of redaction and of the bypass prefix (`>>` stops redaction, not tallies).

- Tally words use the same match modes as triggers (`word` default, `substring` opt-in).
- Reaction can be one emoji (unicode or a custom server emoji) or a short word spelled in letter
  emoji (🇧🇦🇩).
- Seeded default tally **`js`**: word `js` in **substring** mode, reaction 🇧🇦🇩. The Programmer
  ɴᴜʟʟposting "js bad" running joke: JS mentioned, even by accident inside another word
  ("nodejs"), gets BAD. Messages containing a URL are skipped for this tally (as the old bot did),
  so links with `.js` in them don't count.
- Per-tally leaderboard header text, set by mods.
- Optional per-tally cooldown per user (default off) in case someone farms it.

Slash commands can't parse free text like `/leaderboard dotnet modify header "..."`, so it's
subcommands with options (Discord autocompletes the tally names):
- `/leaderboard tally:dotnet` — top 10 with counts, under the tally's header. Anyone.
- `/tally create name:dotnet words:".net, dotnet" reaction::dotnet:` — mods. Optional `match:substring`.
- `/tally words-add|words-remove`, `/tally reaction`, `/tally header text:"Here's the kings of Microsoft"`,
  `/tally delete`, `/tally reset` (clears counts, keeps config), `/tally list` — mods.

## Admin and pause

- **Pause**: `/cia-admin pause duration:2h` (any length, or `forever`) and `/cia-admin resume`. Mods only.
- **Mods** = members with Discord's Manage Messages permission (set via `default_member_permissions`;
  server admins can re-assign per role in Server Settings → Integrations).
- `/cia status` (anyone): paused or not, chances, counts of words/styles.
- `/cia-admin words add|remove|list`, `/cia-admin styles add|remove|list`, `/cia-admin set` (chances,
  bypass prefix, enabled), `/cia-admin channels allow|deny|clear|list` — mods. Mod commands live under
  their own top-level command because Discord sets permissions per top-level command, not per
  subcommand, and `/cia status` is for anyone.
- Errors shown to users are short and friendly; details go to logs.

## Permissions

Needed by the code: View Channels, Send Messages, Read Message History, **Manage Messages**
(delete other people's messages), **Manage Webhooks** (replay as the user), Add Reactions,
Use External Emojis.

Administrator also works, but isn't needed: Manage Messages is what deletes other users' messages.
Trade-off: if the token ever leaks, an Administrator bot hands the whole server to whoever has it.
The server owner's call when generating the invite URL; the code checks for the specific permissions either way
and logs clearly when one is missing.

Gateway intents: `Guilds`, `GuildMessages`, `MessageContent` (privileged; toggle in the portal),
`GuildMembers` not needed (author nickname/avatar come with the message).

## Out of scope
- Sharding, one database per server, Postgres, Docker, Papertrail. Logs go to stdout → journald.
- Hard-coded user IDs.

## Design

```
impl/go/cmd/ciabot/main.go     env config, logger, open DB, start gateway, graceful shutdown
impl/go/internal/config/       env parsing + validation
impl/go/internal/store/        SQLite: guild settings, tallies, counts, webhook cache; embedded migrations
impl/go/internal/redact/       PURE engine: (text, settings, rng) -> (censored, changed). Table-driven tests.
impl/go/internal/match/        shared matcher (word / phrase / substring modes) with code/URL/mention masking (used by both features)
impl/go/internal/bot/          disgo wiring: message pipeline, webhook replay, reactions, slash commands
impl/go/deploy/                host-agnostic example systemd unit (hardened: DynamicUser, StateDirectory, no inbound ports)
```

**Env** (`.env` locally, gitignored; an `EnvironmentFile` under systemd): `DISCORD_TOKEN`,
`CIABOT_DB` (default `$STATE_DIRECTORY/ciabot.db`, else `./ciabot.db`), optional
`CIABOT_DEV_GUILD_ID` (register commands instantly in one server while developing).

**Storage**
- `guild_settings(guild_id PK, settings JSON, updated_at)` — chances, words, styles, channels, pause, prefix.
- `tallies(guild_id, name, words JSON, reaction, header, cooldown_s, PK(guild_id, name))`
- `tally_counts(guild_id, tally, user_id, count, last_at, PK(guild_id, tally, user_id))`
- `webhooks(channel_id PK, webhook_id, token)`

Multiple instances: each instance has its own token, env file and DB; one instance serves any number
of servers with per-server rows.

## Milestones (one issue / PR each)

1. **Scaffold** — tag `dotnet-final`, remove the .NET solution, Go module, env config, slog,
   gateway connect, `/cia status` stub, graceful shutdown, build script producing a static
   linux/amd64 binary, readme rewrite.
2. **Store** — SQLite schema above, defaults (incl. default style list), migrations, tests.
3. **Matcher + redaction engine** — `impl/go/internal/match`, `impl/go/internal/redact` with escalating chances; tests
   with a seeded RNG.
4. **Cover-up pipeline** — message handler: skips, pause, channel lists, delete + webhook replay,
   webhook cache, permission checks.
5. **Admin commands** — `/cia` subcommands and mod gating.
6. **Tallies** — reactions, counts, cooldown, `/tally` and `/leaderboard` with autocomplete.
7. **Deploy docs** — host-agnostic `impl/go/deploy/ciabot.service.example`, readme section on running it
   under systemd and on Developer Portal setup. Host-specific deploy scripts stay out of this repo.

8. **CI + releases** — PR checks and attested release builds (see Contributing and deploys).
9. **Repo hardening** — rulesets, CODEOWNERS, workflow permissions, contributor docs.
10. **Signed pull deploy** — signing script, updater, example units.

Order: 1 → (2, 3 in parallel) → (4, 5, 6) → 7. Milestone 7 only needs 1. 8 needs 1; 9 needs 8;
10 needs 7 and 8.

## Contributing and deploys

Goal: anyone in the community can write features; nothing reaches the running bot without the
maintainer's review and a deploy signature only the maintainer can produce. GitHub holds no secrets.

**Ruled out**
- Self-hosted GitHub runner on the deploy host: GitHub advises against them on public repos, since a
  PR that edits a workflow can run code on that machine.
- CI pushing to the host (SSH or VPN into it): needs inbound access and a credential stored on GitHub.

**Flow**
1. **PR checks** on GitHub-hosted runners: `go build`, `go vet`, `gofmt`, `go test`. No secrets;
   the bot token isn't needed to build or test.
2. **Merge to `main`** requires a PR with one human approval (Claude review comments are welcome but
   don't count), re-approval after new pushes, and green checks.
3. **Release build** on push to `main`: static linux/amd64 binary, SHA-256, and a GitHub build
   provenance attestation (`actions/attest-build-provenance`), published as a GitHub release marked
   *unsigned*.
4. **Deploy approval** = the maintainer runs `impl/go/scripts/sign-release` locally: downloads the release,
   verifies the attestation (`gh attestation verify --repo nullposters/ciabot`) and checksum, signs
   the binary with a minisign key that never leaves their machine, uploads the `.minisig`.
5. **The host pulls**: a sandboxed updater on a timer checks the latest release (outbound HTTPS only),
   verifies the minisign signature against a pinned public key and the checksum, stores the binary in
   its state directory and atomically switches a `current` link. After each run, a small root unit
   restarts the bot if it isn't running the installed release (a `.path` unit can't see the switch:
   inotify follows the symlink). The updater needs no root and no write access outside its state dir.

Why a signature rather than a GitHub setting: several people have admin on this repo and org and
can change rulesets, environments or workflows. A key held only by the maintainer can't be
overridden from GitHub. The public key is committed (`impl/go/deploy/minisign.pub`); that's safe.

**Repo hardening (milestone 9)**
- Ruleset on `main`: PR required, 1 approval, dismiss stale approvals, require approval of the most
  recent push, required status checks, no force-push or deletion.
- `.github/CODEOWNERS`: maintainer owns everything by default (`*`), with explicit lines for
  `/impl/go/`, `/spec/` and `/.github/`; community maintainers are added for their own `impl/` folders.
- Actions: default `GITHUB_TOKEN` read-only; jobs request only the permissions they need
  (`contents: write`, `id-token: write`, `attestations: write` for the release job only);
  no `pull_request_target`; third-party actions pinned to commit SHAs; fork/first-time contributor
  workflows need approval to run.
- Remove the old deploy-era Actions secrets.
- `CONTRIBUTING.md` explains the flow, local dev with a personal test bot, and the review rule.
- The maintainer's own PRs need a second human's approval too (GitHub never lets authors approve
  their own PRs), or the maintainer's admin bypass.

**Blast radius if bad code gets through anyway**
The example unit keeps the bot sandboxed: dynamic user, no home directories, read-only system,
and network egress limited to the public internet: `IPAddressDeny=` loopback, link-local and
private ranges (`10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 fc00::/7 fe80::/10`) with
only the local DNS resolver allowed. Worst case, malicious code misuses the bot's Discord token:
rotate it and redeploy a signed good build.

**Milestone 10 scope (all host-agnostic)**
- `impl/go/scripts/sign-release` (PowerShell and sh): verify, sign, upload.
- `impl/go/cmd/ciabot-updater` (or a `ciabot update` subcommand): poll, verify signature + checksum, switch
  `current` atomically, keep the previous binary for rollback.
- `impl/go/deploy/` examples: `ciabot.service`, `ciabot-updater.service` + `.timer`, `ciabot-restart.service`,
  all with the network restrictions above. Host-specific config stays out of the repo.
