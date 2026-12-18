# Stage 20 · PostgreSQL storage for Swift

At the [planning revision](https://github.com/nullposters/ciabot/commit/733ae00055cd1986b7b74ba772a4220a7bbaf88e), the Swift bot supports SQLite only.

Keep SQLite as the default. Let operators select PostgreSQL with a connection URL. Both backends should produce the same guild state, command results and portable files after concurrent edits, failures and restarts. The [spec](../../../spec/SPEC.md) leaves the engine open in §1 and defines the storage location in §2.1.

## Order of work

| Step | Depends on | Deliverable and exit check |
| --- | --- | --- |
| [20a](prompts/stage-20/20.1.md) | Existing startup rules | Parse a database location in isolation. Test file compatibility, URL validation and secret handling. |
| [20b](prompts/stage-20/20.2.md) | Existing SQLite store | Establish reusable persistence tests against temporary SQLite files, including two handles and reopen. |
| 20c | 20b | Extract storage operations from the four core files below. Run the unchanged SQLite suite and the new tests before adding a driver. |
| 20d | 20a, 20c | Add the PostgreSQL driver, transactions and migrations. Prove concurrent initialization, upgrade and rollback against a disposable server. |
| 20e | 20d | Implement the remaining queries and run the same persistence tests on PostgreSQL. Connect startup only when every store operation works. |
| 20f | 20e | Verify host and container startup, health checks, failure recovery and operator instructions for both backends. |

Start with [20a and 20b](prompts/stage-20/README.md). The Swift startup, guild, transfer, dossier and RAADS-R code is present on this base. No PostgreSQL package, schema or test server is needed for either assignment.

**Sync overlap.** The planning revision includes the role observer. Stage 19 also changes startup, the store and transfers. Recheck the integration revision before 20c and before release.

If the integration revision includes [`SyncStore.swift`](https://github.com/nullposters/ciabot/blob/74af9bca1532fd158c005eab2b2b8a3516e22c6a/impl/swift/Sources/CIABotCore/SyncStore.swift), add a migration for `sync_cursor`, `sync_seen`, `sync_versions` and their indexes. Commit state, pending credits, deduplication and cursor progress together. Publish local changes only after commit. Repeat the sync fixtures, retry and restart tests on both engines. Keep each peer's database independent.

## Selecting the store

[StartupSettings](../Sources/CIABotCore/StartupSettings.swift) passes the parsed location to the store before [CIABot.main](../Sources/CIABot/CIABot.swift) connects to Discord.

| Configuration | Result |
| --- | --- |
| All PostgreSQL settings absent or empty | Use `CIABOT_DB` as a SQLite path, including `:memory:`. A blank or absent path uses the first `STATE_DIRECTORY` entry plus `ciabot.db`, falling back to `./ciabot.db` when the first entry is empty or absent. |
| `DB_URL`, `DB_USERNAME`, `DB_PASSWORD` and `DB_DBNAME` supplied | Use PostgreSQL. The URL is an endpoint with a `postgres://` or `postgresql://` scheme, host, optional port and optional `sslmode`. Verified TLS and port 5432 are defaults. Optional `DB_PORT` overrides the URL port. Explicit `sslmode=require` uses TLS without verifying the server certificate. Allow `sslmode=disable` only for explicit loopback development. |
| Partial PostgreSQL settings, malformed URL or unknown option | Fail startup with a redacted diagnostic. |

Use a typed location with a redacted description. Use the split credential values literally. Decode escaped credentials once in the standalone integration test URL. Keep the URL, passwords, SQL parameters and raw driver errors out of logs, test failures, child processes and exports. Open and migrate before constructing the Discord client. Give distinct, safe diagnostics for configuration, connection and schema failures. A PostgreSQL failure must never select SQLite.

## 20c–20e · Keep one implementation of the bot's rules

Keep the `GuildStore` actor and its package API. Give each transaction a typed session for storage operations such as fetching a tally, saving a day and reading ranked counts. Keep validation, cooldown calculations, consent checks and import decisions shared. Let each adapter own its SQL, bindings and row decoding. Bind values natively, including exclusions. Avoid rewriting SQL strings or passing SQLite types through the shared API.

| Current source | Behavior to preserve in PostgreSQL |
| --- | --- |
| [GuildStore.swift](../Sources/CIABotCore/GuildStore.swift) | `guilds`, `tallies`, `tally_counts`. Seed `js` only with a new guild. Preserve definition order, generations and counts on reorder. Deletion cascades to counts. A recreated tally rejects matches from its previous generation. |
| [DossierStore.swift](../Sources/CIABotCore/DossierStore.swift) | `dossier_people`, `dossier_days`. Keep enlistment generation, the composite key and cascading forget. Retain today plus 89 UTC days. Preserve exact interest spellings and aggregate-only storage. |
| [RaadsCommands.swift](../Sources/CIABotCore/RaadsCommands.swift) | `raads_scores`. Preserve scores 0–240, numeric ID tie-breaking and forget. Saving a score currently works before guild observation. Avoid a new parent-row prerequisite. |
| [ActivityDataStore.swift](../Sources/CIABotCore/ActivityDataStore.swift) | Share a snapshot across settings and data. Preview is read-only. Confirmation rereads current state and commits the whole import or none. Preserve omitted records and export all counts and scores, including entries beyond the top ten. |

**Connections and ordering.** Keep the existing FIFO reservation in `queueRead` so a later command cannot overtake dossier intake. Remove its dependency on the SQLite event loop. Keep SQLite's worker lifecycle, busy timeout, foreign keys, `BEGIN IMMEDIATE`, generation backfill and old RAADS-R upgrade in the SQLite adapter. Evaluate [PostgresNIO](https://github.com/vapor/postgres-nio) with one connection per store initially. Pin a compatible release in [Package.swift](../Package.swift) and `Package.resolved` after checking the existing NIO graph, macOS 14 and Swift 6.4.2 on Linux.

**Transactions.** Keep one connection through commit or rollback. For PostgreSQL reads use [`REPEATABLE READ READ ONLY`](https://www.postgresql.org/docs/current/transaction-iso.html) so a multi-query export sees one snapshot. For writes use `READ COMMITTED` and acquire one [transaction-scoped advisory lock](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADVISORY-LOCKS) in a separate statement before reading any state. Use the same reserved key across store instances, including first observation, imports, pruning and migrations. This serializes writes across guilds as SQLite does today. Measure contention before considering finer locks. Keep Discord I/O outside the transaction.

Bound connection, lock and query waits. On error or cancellation await rollback before releasing the queue. Discard a connection if cleanup fails. Surface an uncertain commit to the caller without replaying the mutation. Test a later independent operation on a fresh connection. Close resources on failed startup and normal shutdown.

**PostgreSQL migrations.** Use a dedicated database and an application-owned schema. Under the write lock, read a schema version ledger, apply outstanding numbered changes in order and record each version in the same transaction as its DDL. Refuse newer versions or unexpected unversioned tables. Start with the six tables above, then add the ranking and expiry indexes in a second migration so the upgrade test can exercise a populated earlier version. Preserve existing SQLite files in place.

- Keep IDs and totals as canonical decimal text with bytewise `"C"` ordering. Match the ranking indexes to the queries. Order totals by length then digits descending, then earliest credit and numeric user ID ascending. Omit `LIMIT` for unbounded queries that use SQLite's `-1`.
- Use a generated `bigint` position for ordering, separate from the tally generation. Generate fresh tokens in Swift on insertion. Retain the stored generation on conflict. Keep settings, definitions and daily totals as Codable JSON text.
- Use `double precision` for fractional times. Keep the Foundation reference epoch for counts and Unix seconds for enlistment. Bind day ranges as `bigint`, including the existing full-width bounds.

## Testing both backends

The baseline on macOS arm64 with Swift 6.4.2 passed **242 core and 96 adapter tests** using the [documented TestingMacros plug-in path](implementation-plan.md#checks-blockers-and-owner-review). The default command could not find that plug-in locally. [SharedFixtures.swift](../Tests/CIABotCoreTests/SharedFixtures.swift) defers `dossiers.json.settings_files` and `sync.json` sections `cases` and `acting` at this revision. Track those separately from storage coverage.

Run `swift test --force-resolved-versions` from `impl/swift/` at each handoff. Keep that suite independent of a server. For PostgreSQL, propose a dedicated `CIABOT_TEST_POSTGRES_URL` and a `PostgresIntegrationTests` suite. Use a disposable local database, a unique schema per test shared by its handles, dummy credentials and deterministic clocks. Clean up only the schema created by that test. Never read the operator's `.env`, `CIABOT_DB` or live data for setup. Skip only when the test URL is absent. An explicitly configured but unusable server must fail the run.

With the test URL set, run `swift test --force-resolved-versions --filter PostgresIntegrationTests`. Verify a nonzero test count and record the PostgreSQL version and results separately. Exercise these cases through the production store, offline from Discord.

1. Start twice concurrently on an empty schema, reopen, upgrade populated v1, inject a migration failure and verify both data and version roll back. Reject an unknown future version.
2. Race two handles on first observation, edits, cooldowns, tally recreation and forget/re-enlist. Check `UInt64.max`, fractional timestamps, ranking ties, exclusions, guild isolation and the day 89/90 boundary.
3. Run the named [catalog](../../../spec/cases/README.md) cases for `settings_file.json.cases`, `topics.json.settings_files`, `data_file.json.imports` and `raads.json.data_files` on both backends. Compare decoded settings and data after reopen and after transfer in each direction. Interleave an export with a write and require a complete before or after snapshot.
4. Force a late constraint failure in a multi-record import, cancel a write, interrupt a connection and test lock timeout. Verify rollback from a second handle, no leaked credentials and recovery without duplicate increments. Retain SQLite-specific legacy and trigger tests.

## 20f · Deployment and cutover

- Update [README.md](../README.md) and [.env-example](../.env-example) with host and Compose examples, database and role setup, schema privileges, TLS trust, connectivity checks and backup/restore instructions. Use placeholders only.
- [Compose](../compose.yaml) pins SQLite to `/data/ciabot.db`. Preserve that default and its volume. Propose an opt-in PostgreSQL override that requires a URL and rejects file paths. Verify the direct and [Tailscale](../compose.tailscale.yaml) configurations with dummy settings. The [bridge](../Tools/egress.nft) and [sidecar](../Tools/exit-node.sh) restrict private destinations. Check reachability from the bot before cutover and keep those protections intact.
- Replace the [Dockerfile](../Dockerfile)'s unconditional SQLite check with a bounded, read-only probe of the selected store's `guilds` table. Keep the gateway heartbeat deadline. A probe must never migrate, seed or contact Discord. Test loss and recovery of the database, stale heartbeat and PostgreSQL with no SQLite file.
- Treat schema upgrades and moving guilds between engines as separate operations. Switching the URL selects an independent store. For a planned move, quiesce all writers, back up the source, export each guild with `dossiers:true` when transferring all activity, then import settings before data into a fresh destination and compare the result. The bot's pause command only stops redaction. Document file limits and fields outside the portable format, including any sync bookkeeping. Keep the source intact.
- Verify a PostgreSQL-capable rollback image before switching the database. [Image rollback](../Tools/update.sh) cannot restore a database or reconcile later writes. Rehearse recovery using disposable data before accepting new writes.
