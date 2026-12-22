# Swift implementation plan

[Stage 19](implementation-plan-sync.md) implements shared server sync and message election for [Swift #211](https://github.com/nullposters/ciabot/issues/211). See the [local verification report](sync-verification.md) and [numbered assignments](prompts/stage-19/README.md).

Stages 1–8 implemented the base spec and its original nine fixture files at `6aced6c`. The merge at `301642c` brought in seven more fixture files and changes to two existing ones. Continue with the [gap analysis and implementation plan for stages 9–18](implementation-plan-extensions.md). The [shared spec](../../../spec/SPEC.md) and [fixture catalog](../../../spec/cases/README.md) define current behavior.

[Stage 20](implementation-plan-postgresql.md) adds optional PostgreSQL storage while keeping SQLite as the default. The [Stage 19 refresh](sync-verification.md) uses the Stage 20 store interface and tests sync on both engines.

## Base implementation order (stages 1–8)

The [base assignments](prompts/README.md) record the dispatch prompts, file ownership and offline acceptance checks used for stages 1–8. The schedule and command paths below describe that revision.

| Stage | Spec | Implemented prerequisites | Scheduling |
| --- | --- | --- | --- |
| 1. Process configuration | §2.1 | Existing executable | May run with 2 |
| 2. Unicode matching and URL detection | §3 | Existing URL matcher and fixture test | May run with 1 |
| 3. Redaction and replay text | §§4.2–4.5 | 2 | Run alone |
| 4. Tallies, leaderboards and reactions | §§5, 9 | 2 | Run alone |
| 5. Embed fixes and tracking | §8 | 2 | Run alone |
| 6. Durable guild state | §§2.1–2.2, 5, 8–9 | 1–5 | Run alone |
| 7. Slash commands and registration | §§2.1, 5.4, 6–7 | 1 and 6, including the rules used by 6 | Run alone |
| 8. Gateway delivery and conformance | §§1, 4–9 | 1–7 | Run alone |

Only stages 1 and 2 can overlap. After both finish, schedule 3, 4 and 5 one at a time in the order shown. They share stage 2 as a prerequisite and can be reordered if needed. Start each dependent stage from a local revision containing the tested prerequisites. A planned API or a test double cannot satisfy a missing implementation.

Within the active stage, letters in the **Needs** column identify substage dependencies. Rows marked **Stage entry** may start together in disjoint files. Keep at most two feature workstreams active across the project. Before assigning a writer, record the base SHA, branch, separate worktree and exclusive source and test paths. Stage 2 owns shared fixture loading in the test target. Assign one writer at a time to the gateway entry point, package manifest and lockfile. [Swift working instructions](../AGENTS.md)

## 1. Process configuration

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 1a. Parse startup settings | Stage entry | Implement trimmed, nonblank `DISCORD_TOKEN`, explicit `CIABOT_DB` or the first `STATE_DIRECTORY` entry plus `ciabot.db`, falling back to `./ciabot.db`. Check valid nonzero `CIABOT_DEV_GUILD_ID` and normalized `CIABOT_COMMAND_NAME`, including length, alphabet, reserved names and the `cia` default. |
| 1b. Apply settings before connecting | 1a | Wire the validated settings into startup. Invalid input names the variable, reveals no token and stops before Discord connects. Section 2.1 takes configuration from the process environment. Retire the starter's direct `./.env` fallback and update its token tests and launch instructions together. Verify with dummy environment values and an isolated working directory. |

## 2. Unicode matching and URL detection

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 2a. Load named fixtures | Stage entry | Reuse the existing URL test's direct JSON loading in Swift Testing. Preserve case names and fail on missing files, malformed data, unsupported versions or mismatches. Verify all `url.json` cases. |
| 2b. Identify terms and masked spans | Stage entry | Parse word and substring modes. Implement simple one-scalar lowercase, whitespace, boundaries and masks for code, URLs and Discord syntax. Preserve original spans. Keep raw URL detection available for tally checks inside code. |
| 2c. Scan for occurrences | 2a, 2b | Return original text spans in leftmost-longest, nonoverlapping order with list-order ties. Run `match.json` and `url.json`, including boundary, masking and Unicode cases. Hand off term parsing, matching and URL/code spans for stages 3–5. |

## 3. Redaction and replay text

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 3a. Compute and apply redactions | Stage entry | Use occurrence index for the capped chance curve. Roll once per occurrence and pick a style only on a hit. Check default chances/styles, scripted draw bounds and consumption, unchanged text, style cleanup and zero-width separators against every section of `redact.json`. No occurrences consume zero draws. |
| 3b. Format replay text | Stage entry | Construct the exact reply quote and link for known, unknown and webhook authors. Count the entire result in Unicode code points. Verify the declared limit, exact text and length outcomes in `replay.json`. |

## 4. Tallies, leaderboards and reactions

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 4a. Define tally and emoji rules | Stage entry | Validate tally names, terms, headers, cooldowns and limits. Parse custom emoji, regional-indicator sequences and Unicode reactions. Verify the `js` defaults, URL skips, once-per-message matching and reaction parsing in all sections of `tally.json`. |
| 4b. Count and rank | 4a | Apply cooldown per guild, tally and original author using the message timestamp. A suppressed count keeps its prior timestamp and still qualifies for a reaction. Check the boundary, top ten, both tie-breakers, empty result and header fallback. Stage 6 makes updates durable. |
| 4c. Select reactions to people | 4a | Validate rule order, chance, users, reaction syntax, duplicates and limits. Consume one percent draw per matching rule, even at 100%. Check the normal and invalid sections of `reactions.json`. This can run alongside 4b. |

## 5. Embed fixes and tracking

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 5a. Resolve eligible links | Stage entry | Validate site/host input and the default rules. Apply code, spoiler and angle-bracket exclusions, punctuation trimming, subdomain precedence and query/fragment handling. Check defaults, links, preview eligibility, sites and hosts in `embed.json`. |
| 5b. Generate fake query values | Stage entry | Change only the eligible ASCII characters in values, preserve keys, separators and escapes, and use randomness independent of redaction. Verify the character masks in `fake_query.json`. |
| 5c. Build reply and replacement content | 5a, 5b | Deduplicate before faking and cap reply links at five. For replacement, rewrite every eligible link in place. Report whether to suppress previews and whether a tracking sticker is due. Verify replacement and tracking sections in `embed_replace.json` and the reply cases in `embed.json`. |

## 6. Durable guild state

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 6a. Define stored records and defaults | Stage entry | Use the earlier stages' types to represent §2.2 settings, tally definitions and counts. Verify the complete defaults table, including empty triggers/reaction rules and the seeded `js` tally. Define how older stored settings acquire default embed rules and use reply mode. |
| 6b. Persist guild changes | 6a | Open the store at the resolved location. First observation seeds each guild once. Validate the entire change against the latest state and save it atomically. Use SQLiteNIO in 6b. Test reopen of a pre-existing guild with zero tallies, rejected writes, concurrent edits and guild isolation in a temporary store. |
| 6c. Persist tally changes and counts | 6b | Atomically apply cooldown and increment, query ranked counts, and distinguish reset from deletion. Delete the seeded tally through the store, reopen and observe the guild again, and verify it stays deleted. Test simultaneous counts, explicit timestamps and ranking ties. |

## 7. Slash commands and registration

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 7a. Declare the command tree | Stage entry | Define all §6 commands under `/<name>`, `/<name>-admin`, `/tally` and `/leaderboard`. Verify server-only scope, Manage Messages default permissions on moderator roots, public leaderboard, other replies ephemeral, and disabled mentions. Deliver the shared duration parser to 7b and 7c. |
| 7b. Handle guild administration | 7a | Implement status, pause/resume, words, styles, settings, channels, embed rules, stickers and user-reaction rules. Check duration limits, autocomplete where specified, old/new responses, list-file fallback and whole-change validation against the real store. |
| 7c. Handle tallies and leaderboard | 7a | Implement every §6.2 tally operation, name autocomplete and leaderboard display. Exercise add/remove, invalid changes, reset, delete, empty and tied standings through simulated interactions. This can run alongside 7b. |
| 7d. Register and serve interactions | 7b, 7c | Exercise the production DiscordBM command adapter using a recording DiscordClient in a SwiftPM test target that imports the executable. Verify command renames replace old registrations, dev mode registers in one guild, and global mode checks for stale guild commands once per guild per run on connect/join. A guild with none receives no cleanup write. Check friendly errors and secret-free diagnostics. |

## 8. Gateway delivery and conformance

| Substage | Needs | Outcome and acceptance |
| --- | --- | --- |
| 8a. Route and filter gateway events | Stage entry | Wire ready/join, interactions and message creation through the real dispatcher. Check the §7 intents and permissions. Ignore edits, DMs, bots, webhooks, system messages, forwards and whole-message bypasses. Exercise separate redaction gates for pauses, thread/parent channel lists, attachments, stickers, polls and forum/media starters. |
| 8b. Deliver and undo webhook replays | Stage entry | Use the channel's own named webhook, the parent for threads, and the specified author name/avatar fallbacks. Disable mentions. Exercise missing permissions, cache reuse, one retry for a stale webhook, post before delete, and removal of the replay on delete failure. Verify the actual requests and the terminal cleanup-failure outcome when both deletes fail. |
| 8c. Compose all message effects | 8a, 8b | Count against the original text and author. Combine redaction and link replacement into at most one surviving replay. Test reply fallback, thread permissions, preview suppression, and one tracking sticker only after a fix is delivered. Target the surviving message for tally reactions then user reactions. Check partial reaction failures and independent random draws. |
| 8d. Verify the complete Swift implementation | 8c | Compare test discovery with every JSON file and section in the catalog, including defaults and invalid inputs. Fail on missing or unhandled families. Run the full offline suite and check non-fixture requirements through startup, store, commands and simulated gateway events. Record revisions, outcomes and gaps for owner review. |

## Checks, blockers and owner review

Run `swift test --force-resolved-versions` from `impl/swift/` at each stage exit. On the planning Mac the starter suite passed when the installed Swift Testing plug-in path was supplied explicitly. If the default invocation reports a missing `TestingMacros` plug-in, the verified local invocation is:

```sh
swift test --force-resolved-versions -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing
```

Stage 6b introduced bundled SQLite via SQLiteNIO. Stage 6a tested the Codable settings representation in memory. Stages 6b and 6c exercised the database on disk. If a spec clause and named fixture disagree, bring the precise conflict and its effect to the owner and hold the affected substage. Changes to shared behavior follow §12 of the current spec in a separately scoped change.

Use the existing package and test commands. Any proposed tool needs explicit owner approval **before generation**, belongs under `impl/swift/Tools/`, and stays outside test targets, discovery and execution. Keep all work local until the owner expressly approves a GitHub push. Closing or merging the tracking PR requires its own explicit owner approval. [Tracking PR #118](https://github.com/nullposters/ciabot/pull/118)
