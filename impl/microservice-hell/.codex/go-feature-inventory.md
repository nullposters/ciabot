# Go bot feature inventory

Read against `main` at `8ab3d3ae0f0990a4de4fedb84cda589cc9f1b7cf`. The [shared spec](../../../spec/SPEC.md) defines externally visible behavior. The boundaries below are proposals for splitting the Go bot into services.

| Proposed boundary | Implemented Go behavior | Reference |
| --- | --- | --- |
| Discord gateway | Starts and stops the Discord session, listens for guild and message events, registers slash commands globally or in a dev guild, and clears stale guild commands in global mode. Routes interactions and resolves channel, thread, and bot permissions. | [Gateway](../../go/internal/bot/bot.go), [commands](../../go/internal/bot/commands.go), [stale commands](../../go/internal/bot/stalecmds.go), [permissions](../../go/internal/bot/perms.go) |
| Guild settings | Validates and stores per-guild defaults and updates, including redaction enablement, pause, trigger words, probabilities, styles, bypass prefix, channel filters, and embed rules. `/cia-admin` edits settings and `/cia status` reports state and tally count. | [Settings store](../../go/internal/store/settings.go), [admin commands](../../go/internal/bot/admin.go), [status](../../go/internal/bot/commands.go), [embed commands](../../go/internal/bot/embedcmd.go) |
| Matching | Supports Unicode-aware word and substring matching, leftmost-longest non-overlapping matches, Discord syntax masking, and URL detection. Redaction and tally matching share these rules. Embed link detection shares the URL and code-span helpers. | [Matcher](../../go/internal/match/match.go), [masking and URLs](../../go/internal/match/mask.go) |
| Redaction decisions | Applies the configured chance curve in match order and draws a style immediately after each successful roll. Builds censored text and returns counts and the change decision. | [Redaction engine](../../go/internal/redact/redact.go) |
| Cover-up and webhook replay | Applies eligibility, channel, and permission checks. Builds mention-safe replays with reply context, manages bot-owned webhooks, replays into the right channel or thread, then deletes the original. Attempts to remove the replay if deletion fails. | [Pipeline](../../go/internal/bot/pipeline.go), [replay](../../go/internal/bot/replay.go), [webhook storage](../../go/internal/store/webhooks.go) |
| Tallies and leaderboards | Seeds the default `js` tally on first guild setup, matches configured terms against the original content, handles URL exclusions and per-user cooldowns, and adds configured emoji to the surviving message. Owns `/tally` administration and `/leaderboard`, including tally-name autocomplete. | [Tally hook](../../go/internal/bot/tally.go), [commands](../../go/internal/bot/tallycmd.go), [tally store](../../go/internal/store/tallies.go), [guild provisioning](../../go/internal/store/settings.go) |
| Embed fixes | Applies per-guild link rewrite rules, replies to the surviving message with fixer links, and suppresses previews when the rules require it and the bot has permission. Exposes rule management under `/cia-admin embeds`. | [Link rules](../../go/internal/embed/embed.go), [embed hook](../../go/internal/bot/embedfix.go), [embed commands](../../go/internal/bot/embedcmd.go) |

The Go binary uses environment configuration, structured logs with credential scrubbing, and a single SQLite store for guild settings, tallies, counts, and webhook credentials. These are infrastructure concerns shared across the proposed boundaries. [Entrypoint](../../go/cmd/ciabot/main.go), [configuration](../../go/internal/config/config.go), [log scrubbing](../../go/internal/bot/logredact.go), [schema](../../go/internal/store/migrations/0001_init.sql).

The Go baseline still uses fixed `/cia` and `/cia-admin` names, plus top-level `/leaderboard` and `/tally`. Configurable command names and per-user reaction rules are planned in the shared spec and absent from this Go snapshot. Track both for conformance and revisit the spec when implementing them. [Configuration and commands](../../../spec/SPEC.md#21-environment-variables), [reactions to people](../../../spec/SPEC.md#9-reactions-to-people).

## Extraction sequence

1. Start with matching and redaction decisions as the two parallel workstreams. Agree on the match result contract before implementing it, including spans and original text, and use scripted draws to verify redaction independently of Discord.
2. Define guild provisioning and settings ownership, then connect the Discord gateway and cover-up orchestration. Preserve one-time guild defaults and atomic settings updates. Retain replay-before-delete behavior and the compensating replay deletion on failure.
3. Connect tallies and embed fixes to the cover-up outcome. Both use original content and choose the replay as their Discord target only after a successful replacement. Preserve tally-before-embed processing and keep redaction filters from disabling these features.
4. Test every shared fixture and the cross-service path. The baseline Go runners cover `match.json`, `url.json`, `redact.json`, `replay.json`, `tally.json`, and `embed.json`. The suite also includes `reactions.json` for the planned feature. [Shared fixture catalog](../../../spec/cases/README.md).

## High-availability design questions

- Decide how gateway replicas coordinate ownership of each active Discord shard and command registration during failover. Keep Discord credentials out of worker messages and logs.
- Define durable ownership for settings, tally counts, webhook credentials, and processing state. Preserve atomic guild provisioning where settings and default tallies meet, and make count deduplication and cooldown updates atomic.
- Use the original message ID and operation identity to design retry and deduplication behavior for replay, deletion, tally increments, and embed replies. Test uncertain Discord responses and crashes between replay and delete. Coordinate webhook creation per channel across replicas.
- Define readiness, graceful shutdown, and rollout checks. Validate failover with repeated delivery, worker restarts, and loss of a replica or backing service in the owner's test environment.
