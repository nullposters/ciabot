# Swift Stage 19 verification

[Issue #211](https://github.com/nullposters/ciabot/issues/211) implements the shared-server behavior from [#193](https://github.com/nullposters/ciabot/issues/193) alongside the [#202 observer](https://github.com/nullposters/ciabot/pull/202). Use the [operator guide](../README.md#shared-server-sync) to review what leaves each database and how to select the authoritative peer.

## PR #212 follow-up fixes · 2026-12-23

The [29 numbered findings](https://github.com/nullposters/ciabot/pull/212) refer to `ec6e6a3` on `features/CIA-193-swift-sync`. Each row identifies a separate writer. For finding `NN`, the branch was `swift/212-fix-NN` and the checkout was `/private/tmp/cia212-fix-NN/impl/swift`. Each writer owned the indicated behavior and its regression coverage. The integration checkout combined shared files and owned the immediate-retry, unrelated-message and lost-commit tests, plus the moderator snapshot withdrawal check.

| Finding | Base | Assigned behavior and primary files |
| --- | --- | --- |
| P1 01 | `ec6e6a3` | Additive dossier records and re-enlistment in `SyncChanges`, `SyncStore`, `SyncEnvelope`, `DossierStore`, `ActivityDataStore` and `StoreSession` |
| P1 02 | `ec6e6a3` | Record retry ordering in `DiscordSync` and batch metadata in `SyncChanges` |
| P1 03 | `ec6e6a3` | Transport loss in `CIABot`, `SyncPresence`, `GatewayEvents`, `DiscordSync` and `SyncUpload` |
| P1 04 | `4ce09b4` | Capture before command writes in `DiscordCommands`, `SettingsTransfer`, `GatewayEvents`, `DiscordSync`, `SyncChannel` and `SyncHistory` |
| P1 15 | `ec6e6a3` | Portable settings defaults in `SyncStore` |
| P1 16 | `b09ae19` | Restart replay before sensitive reads and recording in the Discord adapter |
| P1 17 | `ec6e6a3` | Message metadata in `SyncHistory` |
| P1 22 | `6f8af69` | Refresh superseded score uploads in `SyncChanges` |
| P1 23 | `6f8af69` | Lost commit replies in `GuildStore`, `SyncStore` and `SyncChanges` |
| P2 05 | `91ccbd0` | Lagging peer after empty flushes in `SyncDossierReenlistmentTests`, using the fix for finding 01 |
| P2 06 | `08c38ed` | Initial history boundary in `DiscordSync` and `SyncHistory` |
| P2 07 | `b57dd45` | Interrupted guild discovery in `GatewayEvents` and `DiscordSync` |
| P2 08 | `be6c1e7` | Pending elections and queue capacity in `GatewayEvents` |
| P2 09 | `08c38ed` | Deleted receipts in `DiscordSync` and `SyncHistory` |
| P2 10 | `d0a402d` | Large guild presence requests in `CIABot`, `GatewayEvents` and `SyncPresence` |
| P2 11 | `91ccbd0` | Batched activity reads in `ActivityDataStore`, `StoreSession` and `SyncChanges` |
| P2 18 | `08c38ed` | Pending tally cooldowns in `SyncStore`, `TallyCounts`, `GuildStore`, `StoreSession`, `ActivityDataStore` and both database schemas |
| P2 19 | `a17daae` | Snapshot completion and subsequent history in `DiscordSync` and `SyncHistory` |
| P2 20 | `d0a402d` | Timer retries during ordered reads in `DiscordSync` |
| P2 24 | `8e63752` | Deferred peer credits in `SyncStore`, `SyncChanges`, `GuildStore` and `StoreSession` |
| P2 25 | `05f2e62` | Empty channel policy in `SettingsImport` |
| P2 26 | `5850252` | Interest reaction decisions in `MessagePipeline`, `DossierStore` and `GuildSettings` |
| P2 27 | `96c1ad1` | Interruptible inventory lookups in `SettingsTransfer` |
| P2 28 | `5850252` | Moderator push deadlines in `DiscordSync`, `CIABot`, `DiscordCommands` and `CommandDispatch` |
| P3 12 | `355dbb2` | Settings validation before inventory in `SyncStore`, `SyncHistory` and `SettingsImport` |
| P3 13 | `355dbb2` | Original reaction indices in `SettingsImport` and `GuildSettings` |
| P3 14 | `3984801` | Missing tally diagnostics in `SyncStore` |
| P3 21 | `3984801` | Role claim continuity in `DiscordSyncRoles` |
| P3 29 | `3984801` | Cross-implementation export steps in the Swift README |

The original branch passed 469 tests on macOS. New tests reproduced a successful retry sending a withdrawn record and an unrelated forwarded message blocking history on macOS and Linux. On PostgreSQL 16, losing a successful commit reply leaked both queued and prepared records before the fix. The regression covers both transaction outcomes and a second lost reply during recovery. Two settings fixtures matched the Python exporter byte for byte.

The integration checkout also reproduced an unverifiable deleted receipt, a later download hiding a successful push, expiry during an upload, rejection interrupting a slow read, inventory continuing after cancellation, loss of a pending cooldown and loss of a new tally’s first peer credit. The database restart cases run against both SQLite and PostgreSQL. Each engine also exercises a 5,000-member export and refresh with bounded query counts.

### Integrated checks at `a4f84d7`

Both platforms used Swift 6.4.2 on arm64, SQLite and a disposable PostgreSQL 16.16 instance. The final runs covered 352 core and 158 adapter tests. The integration checkout also fixed and tested original row numbers when the TOML parser skips a malformed entry before an invalid reaction.

| Runtime | Command from `impl/swift` | Result |
| --- | --- | --- |
| macOS | `swift test --force-resolved-versions --jobs 6 -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing` | 510 passed with real embeddings enabled |
| Linux, `swift:6.4.2-noble` | `swift test --force-resolved-versions --jobs 4` | 509 passed, optional `realEmbeddings` skipped |
| Local checkout | `git diff --check ec6e6a3..a4f84d7` and `.build/debug/ciabot --version` | Clean diff check and version `1.0.0-beta.1` |

Discord calls were simulated. The large-guild test exercises targeted [member requests](https://docs.discord.com/developers/events/gateway-events#request-guild-members) and ignores stale responses. A queued push checks the [interaction deadline](https://docs.discord.com/developers/interactions/receiving-and-responding#interaction-response) before preparing and sending the snapshot. That deadline and the first history boundary depend on an accurate system clock. Cancellation stops further inventory requests, though an in-flight request can outlive the caller.

Older peers can ignore the optional dossier generation and miss a duplicate source across re-enlistment. Swift suspends dossier recording during restart catch-up. A pre-upgrade pending credit lacks the author and timestamp needed to restore its cooldown. The new deferred tally tests cover individual peer credits and empty resets. Importing nonempty replacement totals while the tally is still absent locally remains a separate case. No live Discord session or direct cross-language exchange was run.

## PR #212 deletion before re-enlistment · 2026-12-22

One writer worked from `419798a` on `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot/impl/swift`, editing `DossierStore.swift`, `SyncChanges.swift`, `SyncStore.swift`, `SyncChangesTests.swift` and this note.

The [deletion regression](https://github.com/nullposters/ciabot/pull/212#discussion_r5027534416) reproduced when the sender forgot a dossier and recreated it before flushing. The peer kept a queued record from the old file. The two-store tests check same-timestamp re-enlistment, restoration through import, duplicate messages before and during upload, and replay when the first enlistment never reached the peer. A batch with 999 old records checks that the deletion and fresh enlistment stay together.

Swift 6.4.2 passed `swift test --force-resolved-versions` on macOS and Linux arm64. All 469 tests passed on macOS. Linux ran on two CPUs and passed 468 with only `realEmbeddings` skipped. All 44 store scenarios passed on SQLite and PostgreSQL 16 on both platforms. Both executables reported `1.0.0-beta.1`. Discord was simulated.

## PR #212 peer deletions and ordinary imports · 2026-12-22

Both writers started at `066716f` under `impl/swift/`. The detached checkout at `/private/tmp/ciabot-212-self-import-066716f` owned `SyncStore.swift` and `SyncStoreTests.swift` for the [ordinary import fix](https://github.com/nullposters/ciabot/pull/212#discussion_r5025124085). The integration checkout at `/Users/emily/Projects/shitposts/ciabot` on `features/CIA-193-swift-sync` owned `DiscordSync.swift`, `StoreSession.swift`, `SyncChanges.swift`, `SyncDeliveryTests.swift`, `StoreContract.swift`, `SyncChangesTests.swift` and this note. It took over `SyncStore.swift` after integrating the import changes.

Both failures reproduced on the base revision. The [peer deletion tests](https://github.com/nullposters/ciabot/pull/212#discussion_r5025124072) cover explicit deletion, omission from a snapshot, local and remote re-enlistment, transaction rollback and replay after restart. An accepted post follows channel order even if the receipt arrives late. A rejected upload drops withdrawn records and retains unrelated changes. The import tests check that ordinary imports and full snapshots preserve in-flight consent only for the sender's matching enlistment.

Swift 6.4.2 passed `swift test --force-resolved-versions` on macOS and Linux arm64. All 466 tests passed on macOS. Linux ran on two CPUs and passed 465 with only `realEmbeddings` skipped. Both platforms passed all 44 scenarios on each of SQLite and PostgreSQL 16. Both executables reported `1.0.0-beta.1`. Discord was simulated.

## PR #212 receipt recovery and dossiers · 2026-12-22

Four writers started at `846e3e2` and worked under `impl/swift/`. The integration checkout took ownership of combined changes after the parallel assignments finished.

| Checkout | Assigned files |
| --- | --- |
| `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot` | `DossierStore.swift`, `StoreSession.swift`, `SyncChangesTests.swift`, this note and event ordering in `SyncChanges.swift` after integration |
| Detached at `/private/tmp/ciabot-212-receipts-846e3e2` | `DiscordSync.swift`, `SyncHistory.swift`, `SyncDeliveryTests.swift`, `SyncHistoryTests.swift` |
| Detached at `/private/tmp/ciabot-212-consent-846e3e2` | `ActivityDataStore.swift`, `SyncStore.swift`, `SyncStoreTests.swift` |
| Detached at `/private/tmp/ciabot-212-days-846e3e2` | `SyncChanges.swift`, `StoreContract.swift` |

All four regressions failed on the base revision. The [receipt tests](https://github.com/nullposters/ciabot/pull/212#discussion_r5024853455) interrupt two pages of a lookup and verify both a late receipt and a safe resend. The [forget test](https://github.com/nullposters/ciabot/pull/212#discussion_r5024996999) checks both bots, a duplicate record and a push after re-enlistment. The [consent test](https://github.com/nullposters/ciabot/pull/212#discussion_r5024997007) finishes a queued message across a self snapshot. The [import test](https://github.com/nullposters/ciabot/pull/212#discussion_r5024997014) checks both bots after UTC midnight and verifies the export window.

The integrated `swift test --force-resolved-versions` run with Swift 6.4.2 passed all 463 tests on macOS arm64. On Linux arm64 with two CPUs, 462 passed and only `realEmbeddings` was skipped. All 44 store scenarios passed on SQLite and PostgreSQL 16 on each platform. Both executables reported `1.0.0-beta.1`. Discord was simulated.

## PR #212 omitted random mode · 2026-12-22

One writer worked from `2dbf3bf` on `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot/impl/swift`, editing `SyncStore.swift`, `StoreContract.swift` and this note. The [Python export case](https://github.com/nullposters/ciabot/pull/212#discussion_r5024752160) failed on both SQLite and PostgreSQL before the fix. Both `settings` and `state` kept `keywords` when the peer omitted `random_mode`.

The new store scenario confirms that sync restores `words`, an explicit `keywords` still applies and an ordinary import preserves an omitted mode. All 43 store scenarios passed on each engine. The full macOS Swift 6.4.2 run passed 323 core and 138 adapter tests.

## PR #212 catch-up and PostgreSQL contention · 2026-12-22

One writer worked from `9276bd5` on `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot/impl/swift`. The local patch covers `DiscordSync.swift`, `SyncDeliveryTests.swift`, `PostgresMigrationTests.swift` and this note.

- [Swift checks](https://github.com/nullposters/ciabot/actions/runs/51177672669/job/158063651653) reported four schema initialization failures. PostgreSQL logged five-second timeouts on `pg_advisory_xact_lock`. Migration and integration tests now share the serialized suite because their schemas share the writer lock. The concurrent startup and timeout tests still exercise competing connections.
- The [catch-up regression](https://github.com/nullposters/ciabot/pull/212#discussion_r5024367159) reproduced a stalled upload before the fix. With backlogs of 2 and 100 messages, two timer ticks now deliver two local edits while the second download waits. The cursor stays at the first message until the download completes. The subsequent moderator push includes the peer's last edit.

`swift test --force-resolved-versions` with Swift 6.4.2 and PostgreSQL 16.16 passed all 323 core and 138 adapter tests on macOS arm64 with the explicit TestingMacros path. Linux arm64 passed 460 tests on two CPU cores and skipped only `realEmbeddings`, which passed on macOS. Both executables reported `1.0.0-beta.1`. Discord was simulated.

## Replay after deletion or import · 2026-12-22

Both writers started at `d59c1dd` in `impl/swift/`. The detached checkout at `/private/tmp/ciabot-212-tally-d59c1dd` owned `SyncStore.swift` and `SyncStoreTests.swift`. The integration checkout at `/Users/emily/Projects/shitposts/ciabot` on `features/CIA-193-swift-sync` owned `SyncChanges.swift`, `SyncChangesTests.swift` and this note.

The focused macOS run passed 21 core and three adapter tests. Replaying a count after [tally recreation](https://github.com/nullposters/ciabot/pull/212#discussion_r5024124979) left the tally empty for both queued and prepared deletions. Replaying a record after [dossier import](https://github.com/nullposters/ciabot/pull/212#discussion_r5024124997) left the sender and peer at four messages each.

## Startup follow-up · 2026-12-22

Both writers started at `f08a873` in `impl/swift/`. The integration checkout at `/Users/emily/Projects/shitposts/ciabot` on `features/CIA-193-swift-sync` owned `SyncHistory.swift`, `SyncStore.swift`, `SyncDeliveryTests.swift` and this note. The detached checkout at `/private/tmp/ciabot-212-scope-f08a873` owned `GatewayEvents.swift` and `GatewayEventsTests.swift`.

The focused macOS run passed 17 core and 32 adapter tests. It verified that [writes survive a failed channel head lookup](https://github.com/nullposters/ciabot/pull/212#discussion_r5023963945) and that [a disconnect during validation preserves unrelated guild counts](https://github.com/nullposters/ciabot/pull/212#discussion_r5023963976).

## Nine findings from the [PR #212 review](https://github.com/nullposters/ciabot/pull/212#issuecomment-7966743699) · 2026-12-22

All writers started at `bced303` and worked from `impl/swift/`. The integration checkout took ownership of the combined changes after the parallel assignments finished.

| Checkout | Exclusive files during parallel work |
| --- | --- |
| `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot` | `DiscordSync.swift`, `SyncChanges.swift`, `SyncChangesTests.swift`, `CIABot.swift`, `DiscordSyncRoles.swift`, `SyncModeIntegrationTests.swift`, `README.md`, `.codex/sync-verification.md` |
| Detached at `/private/tmp/ciabot-212-ledger-bced303` | `ActivityDataStore.swift`, `DossierStore.swift`, `StoreSession.swift`, `SyncStore.swift`, `SQLiteStoreDatabase.swift`, `PostgreSQLDatabase.swift`, `PostgresMigrationTests.swift`, `StoreContract.swift`, `SyncStoreTests.swift` |
| Detached at `/private/tmp/ciabot-212-delivery-bced303` | `SettingsTransfer.swift`, `SyncHistory.swift`, `SyncUpload.swift`, `DiscordSyncTests.swift`, `SyncHistoryTests.swift`, `SyncDeliveryTests.swift`, `SyncIntegrationTests.swift` |
| Detached at `/private/tmp/ciabot-212-gateway-bced303` | `GatewayEvents.swift`, `SyncPresence.swift`, `GatewayEventsTests.swift`, `SyncOversizeTests.swift` |

The integrated build passed `swift test --force-resolved-versions` with Swift 6.4.2 on both macOS and Linux arm64. Each ran 320 core tests and 136 adapter tests, including SQLite, PostgreSQL 16, schema upgrades and `realEmbeddings`. Both executables reported `1.0.0-beta.1`. The macOS run selected the installed TestingMacros plugin explicitly. The Linux run used the Swift 6.4.2 Noble image.

| Regression | Coverage |
| --- | --- |
| Queued replacements and channel order | The [store contract](../Tests/CIABotCoreTests/StoreContract.swift) runs on both engines. It covers forgotten files, deleted scores, settings changes, tally removal, credits across resets and re-enlistment across restart. The channel's accepted tally names and enlistments survive independently of pending local edits. |
| Upload retries and pushes | [Delivery tests](../Tests/CIABotAdapterTests/SyncDeliveryTests.swift) simulate a lost response, an extended outage, 404 and 410 attachments and new edits during every upload. [Queue tests](../Tests/CIABotCoreTests/SyncChangesTests.swift) check displaced credits at the snapshot boundary. [Oversize tests](../Tests/CIABotCoreTests/SyncOversizeTests.swift) verify that a later score deletion is still delivered. |
| Privacy and election | [Gateway tests](../Tests/CIABotAdapterTests/GatewayEventsTests.swift) cover permission changes during startup, fresh sessions, member departure and rejoin, replay before resume and interaction acknowledgement during a blocked lookup. |

Discord requests were simulated with dummy credentials. Live Discord, hosted CI and direct exchanges with Go or Python remain unverified for this revision. Read the [storage and rollback guide](../README.md#storage-and-rollback) before upgrading.

## PR #212 follow-up · 2026-12-22

Both fixes started at `635d7e1`. The integration checkout owns the final files under `impl/swift/`.

| Writer and worktree | Scope and regression |
| --- | --- |
| Integration on `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot` | [Reset ordering](https://github.com/nullposters/ciabot/pull/212#discussion_r5023313001) in `SyncChanges.swift` and the pending replacement check in `SyncStore.swift`. `SyncChangesTests.swift` reproduces a two-bot reset race with duplicate delivery. `StoreContract.swift` checks intervening peer counts and dossier activity during a snapshot on both databases. |
| Inventory at detached `635d7e1` in `/private/tmp/ciabot-212-inventory-635d7e1` | [Inventory refusal](https://github.com/nullposters/ciabot/pull/212#discussion_r5023313016) in `SettingsTransfer.swift`, `SyncHistory.swift` and the inventory handling in `SyncStore.swift`. `SyncHistoryTests.swift` and `DiscordSyncTests.swift` exercise refused settings and snapshots, valid sibling events, transient retries and the next outbound upload. |

Before the fixes, the reset left the sender at two and its peer at one. Snapshot tests also retained an extra count and dossier message on both databases. A simulated Discord 403 blocked a valid sibling event and the next upload. After integration, `swift test --force-resolved-versions` with Swift 6.4.2 passed all 315 core and 121 adapter tests on both macOS and Linux arm64, including PostgreSQL 16, SQLite and `realEmbeddings`. The simulated 429 and 503 responses left the post eligible for retry. Both binaries reported `1.0.0-beta.1`.

## Refresh for 1.0.0-beta.1 · 2026-12-22

Codex was the sole writer on `swift/211-sync-refresh` in `/Users/emily/Projects/shitposts/ciabot`. The branch starts at `origin/main` (`482386609f869c627c499362495da1eb4e3b77c3`) after Go PRs #218–225. It adapts [#212](https://github.com/nullposters/ciabot/pull/212) at `74af9bca1532fd158c005eab2b2b8a3516e22c6a` to the current database and startup code. Changes are confined to `impl/swift/` under `Sources/`, `Tests/`, `.codex/`, the Swift package files, `.env-example` and `README.md`. All package versions and revisions stayed pinned.

| Check | Result |
| --- | --- |
| Linux arm64, Swift 6.4.2, PostgreSQL 16 and SQLite | All 314 core and 117 adapter tests passed, including `realEmbeddings` with the local encoder and model. |
| Linux debug executable | `--check-database` passed against both disposable stores. With `--require-postgresql`, PostgreSQL passed and SQLite was rejected. |
| macOS arm64, Swift 6.4.2, PostgreSQL 16 and SQLite | 430 passed. Only `realEmbeddings` was skipped. The explicit TestingMacros path below was needed. Both platforms reported `1.0.0-beta.1` for `ciabot --version`. |
| [Store contract](../Tests/CIABotCoreTests/StoreContract.swift) and [PostgreSQL](../Tests/CIABotCoreTests/PostgresIntegrationTests.swift) | Both engines passed the 24 sync cases and 37 store scenarios. Checks cover retry after a lost response, local credits across peer deletion and recreation, edits during upload, omitted records and isolation across guilds. A failed cursor write rolled back PostgreSQL state and metadata together. Replay succeeded after reopening. |
| [Schema upgrade](../Tests/CIABotCoreTests/PostgresMigrationTests.swift) | Tested an upgrade from populated version 2, rollback of failed migration and rejection of a future schema. Read the [rollback instructions](../README.md#storage-and-rollback) before startup. |
| [Election](../Tests/CIABotCoreTests/SyncElectionTests.swift), [dossiers](../Tests/CIABotCoreTests/DossierSettingsTests.swift) and [two peers](../Tests/CIABotAdapterTests/SyncIntegrationTests.swift) | All 11 election cases, 25 dossier settings cases and the offline two-bot test passed. |
| Go and Python on the same checkout | Go tests matching `Sync\|RoleHandshake\|Acting` passed in `internal/bot`, `internal/config` and `internal/store`. Python passed 158 tests selected by `-k sync` in `test_sync.py`, `test_sync_roles.py` and `test_spec_cases.py`. |

Both Swift runs used `swift test --force-resolved-versions --jobs 6` and a disposable database via `CIABOT_TEST_POSTGRES_URL`. Linux also used `CIABOT_TEST_TOPIC_EXECUTABLE` and `CIABOT_TEST_TOPIC_MODEL`. Discord was simulated. The shared fixtures exercise wire compatibility. Live Discord, a direct exchange between languages and hosted CI remain unverified for this local revision.

## Original SQLite verification · 2026-12-17

### Revisions and work split

- Main and #202 merge base `733ae00055cd1986b7b74ba772a4220a7bbaf88e`
- [Implementation plan](implementation-plan-sync.md) and common worktree base `bf16c5b4c3db387de510107c9acc432e0d70cc64`
- Integrated source and tests `7e2b7a22a68e680c350ed2d9bb891cea04862a4a` on `features/CIA-193-swift-sync`
- Platform on 2026-12-17 was macOS arm64, Apple Swift 6.4.2. The lockfile kept every existing package version and revision. Swift Crypto and Swift Log are direct dependencies.

The [numbered assignments](prompts/stage-19/README.md) list the source and test paths under `impl/swift/`. The integration branch owns the final combined files.

| Branch and worktree | Assignments and file ownership |
| --- | --- |
| `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot` | 19c, 19e and 19i. Guild and activity stores, deduplication, queue, the transaction helpers in settings and dossier paths, original message IDs, RAADS-R writes, fixture catalog, store and two-peer tests, final documentation |
| `swift/211-19a` in `/private/tmp/ciabot-211-19a` | 19a and 19h. Package files, portable activity reader, event codec, election, command definitions, dispatch, Discord command adapter, corresponding tests, sync fixture runner and operator guide |
| `swift/211-19b` in `/private/tmp/ciabot-211-19b` | 19b, 19d and mode coverage for 19i. Dossier settings, scoring, consent, interest administration and reactions, startup settings, channel checks, observer validation and mode tests |
| `swift/211-19g` in `/private/tmp/ciabot-211-19g` | 19f, 19g and 19h delivery. Discord entry point, gateway intake, presence, history, send and push worker, bounded downloads, recording client and associated adapter tests |

Channel validation moved to `SyncChannel` before the gateway work. The final settings merge shares one validation path for moderator previews, confirmed imports and received state. The pipeline passes the original message ID when it commits either kind of credit.

### Offline evidence

| Check | Result |
| --- | --- |
| [Sync cases](../Tests/CIABotCoreTests/SyncFixtures.swift) | All 24 named rows passed against the decoder and temporary SQLite databases, with no outbound changes. |
| [Election](../Tests/CIABotCoreTests/SyncElectionTests.swift) | All 11 named rows passed. Additional checks cover forced ties and large IDs. |
| [Dossier settings](../Tests/CIABotCoreTests/DossierSettingsTests.swift) | All 25 named rows passed, including persistence, canonical interests, examples, reactions and channel lists. |
| [Fixture catalog](../Tests/CIABotCoreTests/SharedFixtures.swift) | No deferred sections. Missing files, version mismatches and unexpected or missing sections fail the checks. |
| [Role example](../../../spec/roles-v1.json) | All four #202 tests passed, covering wire compatibility, lease replacement and expiry, observer scope and wrong-guild rejection. |
| [Two Swift replicas](../Tests/CIABotAdapterTests/SyncIntegrationTests.swift) | Two bot IDs and two SQLite stores used one simulated private channel. The same bot won on both sides. One set of reactions appeared. Replaying an accepted upload after losing the response produced one tally increment and one dossier message. After a restart and a moderator push, settings and full activity exports matched and peer-only entries were removed. |
| [Store ordering](../Tests/CIABotCoreTests/SyncStoreTests.swift) and [outbound queue](../Tests/CIABotCoreTests/SyncChangesTests.swift) | Failed writes rolled back records, deduplication, versions and progress. Tests cover the 14-day source boundary, late snapshots, stale deletions, concurrent edits, peer replacements before local receipt, tally recreation, 1,000 events, 8 MiB and oversized push refusal. |
| [Mode isolation](../Tests/CIABotAdapterTests/SyncModeIntegrationTests.swift) | Explicit and inferred role-only sessions announced and polled without state traffic. Explicit and inferred state-only sessions replicated without role traffic. Active and passive `both` exchanged both protocols. A wrong expected guild stopped both before any attachment request. |
| [Gateway](../Tests/CIABotAdapterTests/GatewayEventsTests.swift) and [delivery](../Tests/CIABotAdapterTests/DiscordSyncTests.swift) | Passive operation, a second guild, queued decisions, status changes, member departure, failed sends, independent edits during upload, private command handling and simulated intent refusal passed. [History](../Tests/CIABotAdapterTests/SyncHistoryTests.swift) resumed through multiple pages and a transient gap. |

### Commands and limits

Run from `impl/swift/`. The baseline had 242 core and 96 adapter tests. On the integrated revision, Swift Testing reported 272 core tests in 18 suites and 110 adapter tests in eight suites. Of these, 381 passed and one optional test was skipped. There were no failures. The Stage 19 filter ran 11 core and four adapter tests. Each parameterized test reported its individual rows. The whitespace check passed.

```sh
swift test --force-resolved-versions --filter 'SyncIntegrationTests|SyncFixtures|SyncElectionTests|DossierSettingsTests|sharedFixtureCatalog|invalidFixtures|syncRole|swiftObserver|swiftHandshake'
swift test --force-resolved-versions
git diff --check 733ae00..7e2b7a2
```

Both standard Swift commands passed on the integrated revision. The linker reported missing Command Line Tools library and framework search paths but completed successfully. Some incremental builds on this Mac failed during compilation when the toolchain omitted the `TestingMacros` plugin. The focused checks also passed with the installed plugin selected explicitly. No package or CI settings depend on this path.

```sh
swift test --force-resolved-versions --jobs 5 -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing
```

The optional `realEmbeddings` check stayed disabled. Docker was unavailable locally, so the Linux CI environment remains unverified. All Discord traffic was simulated with dummy credentials. Wire compatibility was checked against the shared fixtures. A live Discord session and direct Go/Python exchanges remain unverified. The refusal test reproduces DiscordBM 1.16.2’s structured 4014 warning with its event stream still open. Recheck that signal on a DiscordBM upgrade.

Inbound progress survives a restart. Unsent changes retry in memory until the process stops. If an instance stops with unsent changes, compare exports before choosing a peer for another manual push. That push removes records missing from the sender. No production configuration, deployment, push or issue status change was part of verification.
