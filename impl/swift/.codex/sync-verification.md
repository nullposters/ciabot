# Swift Stage 19 verification

[Issue #211](https://github.com/nullposters/ciabot/issues/211) implements the shared-server behavior from [#193](https://github.com/nullposters/ciabot/issues/193) alongside the [#202 observer](https://github.com/nullposters/ciabot/pull/202). Use the [operator guide](../README.md#shared-server-sync) to review what leaves SQLite and how to select the authoritative peer.

## Revisions and work split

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

## Offline evidence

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

## Commands and limits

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
