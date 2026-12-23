# Stage 19 · Shared server sync and message election

**Stage 19 is implemented locally.** See [verification and remaining checks](sync-verification.md) for [Swift #211](https://github.com/nullposters/ciabot/issues/211). [PR #202](https://github.com/nullposters/ciabot/pull/202) supplied the §13.7 observer. This plan records the starting point for [#193](https://github.com/nullposters/ciabot/issues/193) and how Swift adds §§13.1–13.6.

The original work in `impl/swift/` on `features/CIA-193-swift-sync` started from [`733ae00055cd1986b7b74ba772a4220a7bbaf88e`](https://github.com/nullposters/ciabot/commit/733ae00055cd1986b7b74ba772a4220a7bbaf88e) with [19a and 19b](prompts/stage-19/README.md). The refresh on `swift/211-sync-refresh` uses the shared store session for both SQLite and PostgreSQL. Use the current [spec](../../../spec/SPEC.md) and [fixture contracts](../../../spec/cases/README.md) for transfers and sync. [Stages 9–18](implementation-plan-extensions.md) describe an older transfer format.

## Scope of #211 at the planning revision

| Issue requirement | Status after #202 | Assignment |
| --- | --- | --- |
| Announce, validate, refresh and expire role claims, then log owners | Implemented by [SyncRoles](../Sources/CIABotCore/SyncRoles.swift) and [DiscordSyncRoles](../Sources/CIABot/DiscordSyncRoles.swift). Preserve the existing observer. | 19d, 19g and 19i test compatibility |
| Validate a private channel and isolate the synced server | The observer checks a known guild. State sync must discover the guild from the channel and validate it on ready. | 19d, 19g |
| Replicate settings, tallies, pause, counts, dossiers and RAADS-R scores | All eight `sync.json` events, durable ordering and deduplication, local capture, catch-up and retry remain. | 19a–19c, 19e–19f |
| Elect one bot before any message effect | Track online peers, support passive mode and handle denial of the presence intent. Commands stay independent. | 19a, 19g |
| Serve moderator `/<name>-admin sync push` | Send one complete snapshot and remove omitted records when applying it, including on the sender. | 19c, 19e–19f, 19h |
| Verify and document the result | Exercise deferred cases, restart and protocol isolation. Document the first push and the existing observer configuration. | 19a–19d, 19i |

**Offline baseline.** On macOS arm64 with Swift 6.4.2, `swift test --force-resolved-versions` passed all 242 core and 96 adapter tests. These include [three core handshake tests](../Tests/CIABotCoreTests/SyncRoleTests.swift) and [one wrong-guild check](../Tests/CIABotAdapterTests/DiscordSyncRolesTests.swift). The [fixture catalog](../Tests/CIABotCoreTests/SharedFixtures.swift) deferred three sections totaling 60 rows at this baseline. The integrated runners now cover all three.

## Swift paths at the planning revision

| Found on this base | Consequence for Swift |
| --- | --- |
| [GatewayEvents.enqueue](../Sources/CIABot/GatewayEvents.swift) drops bot authors and reserves dossier intake before delivery. | Recognize state posts before the bot filter. The observer already polls its own history. Elect at receipt, ahead of intake and the overflow path. A delayed worker must use the original decision. |
| [MessagePipeline](../Sources/CIABotCore/MessagePipeline.swift) knows the source message ID, but its count and dossier writes omit it. | Thread the original ID through both writes. Persist deduplication with the successful change. A replay ID cannot identify the source. |
| [GuildStore](../Sources/CIABotCore/GuildStore.swift) serializes SQLite transactions. [Activity imports](../Sources/CIABotCore/ActivityDataStore.swift) intentionally retain omitted records. | Share transaction internals. A full `state` must remove omitted records atomically. Preserve ordinary import behavior. |
| [SettingsFile](../Sources/CIABotCore/SettingsFile.swift) exports interests but omits their examples, reactions and dossier channels. [SettingsTransfer](../Sources/CIABot/SettingsTransfer.swift) makes dossier inclusion optional. | Round-trip all settings before sending them. Use one complete snapshot with dossiers explicitly included for every push. Track the ordinary `export data:true` option discrepancy separately from sync. |
| [Python](../../python/ciabot/sync.py) implements the full event family. [Go](../../go/internal/bot/sync.go) has partial support. | Use them for interoperability examples. Swift has dossiers and scores, so it must handle all eight events and originate complete pushes. |

## Configuration and observer compatibility

**Decision for Swift #211.** `CIABOT_SYNC_MODE` selects `roles`, `state` or `both`. Only an explicit `both` starts both protocols. This is a Swift extension to [§§2.1 and 13](../../../spec/SPEC.md). The merged [#202 observer](../README.md#role-handshake-observer) remains the compatibility baseline. Other implementations need no changes to exchange either file.

All enabled modes require a valid `CIABOT_SYNC_CHANNEL` and `CIABOT_SYNC_PEERS`. The role settings are `CIABOT_SYNC_ROLE_GUILD` and `CIABOT_SYNC_ROLES`.

| Explicit mode | Role settings | Role announcements | State replication and moderator push | Message handling in the shared guild |
| --- | --- | --- | --- | --- |
| `roles` | Both required | Yes | Off | Ordinary local behavior, no election |
| `state` | Absent | Off | Yes | §13.6 election while sync is running |
| `both` | Both required | Yes | Yes | Same election as `state` |

**When the mode is unset**, resolve it once at startup. No channel, peers or role settings leaves sync disabled. A valid channel and peers alone select `state`. A complete #202 configuration selects `roles`, including when the role list is `none`. Adding `CIABOT_SYNC_ACT` never opts an observer into replication.

Reject unknown modes, missing dependencies and contradictory settings before connecting. In particular, refuse `state` with role settings and reject partial role configuration instead of falling back to sharing data. Name the invalid variable. At ready time check the channel's privacy and permissions. In `both`, verify the channel belongs to the expected role guild before either protocol exchanges data. Keep role claims, cursors and state versions independent.

`CIABOT_SYNC_ROLES=none` announces an empty claim. `CIABOT_SYNC_ACT` separately controls whether this bot can win the election in `state` or `both` and defaults to true. With `false`, Swift advertises Idle and skips message effects while state sync runs. It still answers commands, replicates changes in both directions and accepts authorized pushes. If channel validation fails, §13.6 restores ordinary local handling. A passive bot needs another active peer to handle messages while sync runs.

### Initial Swift rollout

Use these settings alongside the required channel, peer list and expected guild ID after the feature ships.

```dotenv
CIABOT_SYNC_MODE=both
CIABOT_SYNC_ROLES=none
CIABOT_SYNC_ACT=false
```

Review the peer list before switching an observer to `both`. Swift uses `CIABOT_SYNC_PEERS` for both protocols. Include only trusted state participants. [Go](../../go/internal/config/config.go) and [Python](../../python/ciabot/config.py) also support `CIABOT_SYNC_ROLE_PEERS` for separate role trust. A role claim never grants state access. Remove dormant channel and peer settings before upgrading if the bot should remain unsynced.

Choose the bot with authoritative records for the first manual push. Verify that Swift converges, stays out of message handling and catches up after restart. Enable acting only after that verification. The startup mode belongs to the process environment and must stay out of replicated settings.

## Data flow and failure boundaries

1. **Validate the channel.** Parse environment values before connecting. Once ready, resolve the guild, effective privacy and bot permissions. A failed check disables the affected protocol until restart. Keep processing unrelated events. Never fetch or post sensitive attachments before validation.
2. **Receive in order.** On first activation save the channel head, including an empty-channel baseline. After restart read newer history oldest first. Serialize catch-up and live events so a newer arrival cannot advance the saved position past an unprocessed page. A download or database failure must be retryable. Role history has its own short lookback.
3. **Apply once.** Validate sender and envelope, then individual events. Use one store transaction for the accepted changes, seen IDs, replacement versions and progress. Distinguish invalid input from failed persistence. Keep event versions as numeric message ID and original array index. The `state` version bounds older replacements, including records it deleted. Unseen, eligible `count` and `record` deltas still apply.
4. **Publish local changes.** Capture only committed writes for the active guild. Queue immutable per-message deltas and keys to read for replacements. Resolve current replacement values at send time. Send deltas first, retain failed work, and process the sender's copy through the inbound path. Keep all Discord I/O outside SQLite transactions.
5. **Push deliberately.** Order queued changes and a single consistent settings/data snapshot so increments already included cannot arrive again as new deltas. Refuse an oversized snapshot intact. Apply the resulting post on every participant, including the sender. Never auto-push at startup.
6. **Act once.** Use a snapshot of guild membership and online presence at arrival. If another bot wins or there is no candidate, skip every message effect. Commands bypass election. If presence is refused, retain sync with peers treated as offline. Presence changes can cause short disagreements between bots. Source-ID deduplication still protects counts and records.

## Proof of completion

- Run all [24 sync cases and 11 elections](../../../spec/cases/sync.json) plus [25 dossier settings cases](../../../spec/cases/dossiers.json) at this base. Discover the live rows by name. Move all three sections from `deferred` to `covered` only when their assertions pass. Keep [roles-v1.json](../../../spec/roles-v1.json) as a separate handshake test.
- Use temporary SQLite stores and a recording Discord client to prove convergence through duplicates, out-of-order replacements, restart, a failed send, a full push and a concurrent edit. Check a second guild, the passive peer and a role-only observer for unintended effects.
- Run the [locked package check](../../../.github/workflows/swift.yml) at each integration point. Report baseline differences, actual revisions, any unverified platform and results for each explicit and inferred mode. No production data, live messages, deployment or publication are part of these assignments.
