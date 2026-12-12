# Stage 10 — Feature switches, exclusions and reactions

Use the [extension plan](../../implementation-plan-extensions.md#10-feature-switches-exclusions-and-reactions), [shared spec](../../../../../spec/SPEC.md) and [fixture catalog](../../../../../spec/cases/README.md). Drafted against `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0` on `features/CIA-112-swift-rewrite`. Record the actual integrated base, branch, worktree and exclusive paths for each writer per the [dispatch instructions](../README.md).

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [10.1 Persist policy and resolve exclusions](10.1.md) | 10a | Stage entry for pure policy |
| [10.2 Expose the policy](10.2.md) | 10b | 9a, 10a |
| [10.3 Gate work against the original author and channel](10.3.md) | 10c | 10a |
| [10.4 Filter leaderboards before truncation](10.4.md) | 10d | 9a, 10a |
| [10.5 Arbitrate spelled reactions](10.5.md) | 10e | Stage entry for selector and fixture work, 10c for pipeline wiring |

Start the pure work in 10a and 10e independently. Hand off `GuildSettings.swift` and its tests with 9b, and `GuildStore.swift` and its tests from 10a to 10d. Sequence 10b and 10d on the command dispatch and Discord adapter files, and coordinate their handoff with any remaining stage 9 command edits. 10c owns pipeline and delivery tests until the 10e integration. 10a supplies the typed exclusion policy to all consumers and later settings transfer (16b). 10c supplies the original-message eligibility contract for random redaction (11c), embed delivery and stickers (12c–d), topic tallies (14b) and dossier recording (15c). Dossier command access uses 10a's policy in 15d.

The plan proposes withholding an affected feature or result and logging a transient role lookup failure when current roles are necessary. Preserve stored data and flag this as open for owner review in 10c and 10d. A confirmed departed leaderboard user has no roles under the spec.

Run the focused checks in each assignment and `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Use offline Swift Testing, dummy credentials, temporary SQLite and the recording Discord client. Report the revisions, named cases, outcomes and gaps. Coordinate catalog registration for exercised sections with the shared catalog owner (18a) and report outstanding discovery failures separately from regressions. Leave the work local.
