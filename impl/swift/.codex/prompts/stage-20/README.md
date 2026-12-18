# Stage 20 · Initial PostgreSQL assignments

Read the [plan](../../implementation-plan-postgresql.md), [Swift instructions](../../../AGENTS.md), [dispatch guide](../README.md#dispatch) and [implementation prompt](../implement-feature.md).

Both assignments can start from the SQLite implementation tested at `733ae00055cd1986b7b74ba772a4220a7bbaf88e`. Append each suffix to the integration branch name. Record the actual base, branch, worktree and exclusive paths before dispatch and work from `impl/swift/` in each checkout.

| Assignment | Branch suffix | Proposed worktree |
| --- | --- | --- |
| [20a · Parse database locations](20.1.md) | `-20a` | `/private/tmp/ciabot-postgresql-20a` |
| [20b · Establish persistence tests](20.2.md) | `-20b` | `/private/tmp/ciabot-postgresql-20b` |

Keep the first two assignments independent. The 20c store owner takes the shared store files after 20b. Give one owner the manifest and lockfile in 20d and one owner startup and the executable entry point in 20e. Keep the fixture catalog unchanged. Recheck the [sync overlap](../../implementation-plan-postgresql.md#order-of-work) when taking those files.

Run the focused command in each prompt and verify the named tests ran. Run `swift test --force-resolved-versions` on integration. Report revisions, changed paths, failures relative to the baseline and any gaps. Use temporary stores and dummy inputs throughout.
