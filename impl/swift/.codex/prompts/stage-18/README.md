# Stage 18 — Integrated conformance

Use the [extension plan](../../implementation-plan-extensions.md#18-integrated-conformance), [shared spec](../../../../../spec/SPEC.md) including planned behavior, and [fixture catalog](../../../../../spec/cases/README.md). Track fixture coverage and run the package checks as stages 9–17 land. Close the stage on their integrated revision. Use that revision for 18b, then integrate 18a and 18b before the final 18c run.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [18.1 Reconcile fixture discovery](18.1.md) | 18a | Incremental during 9–17. Closure requires integrated 9–17. |
| [18.2 Verify interactions between features](18.2.md) | 18b | Integrated 9–17 |
| [18.3 Run and report release checks](18.3.md) | 18c | 18a, 18b. Run the same package check at earlier stage exits. |

Follow the [dispatch instructions](../README.md). Record the tested base, branch, worktree and exclusive paths for each assignment. Give 18a sole ownership of the common fixture catalog and coordinate feature-runner changes with their owners. Give 18b the designated cross-feature test files. Send production fixes to the owning assignment and rerun affected checks on the integrated revision. Run `swift test --force-resolved-versions` from `impl/swift/` with dummy credentials and offline Discord fixtures.

Carry the [open owner decisions](../../implementation-plan-extensions.md#decisions-review-and-blockers) into the report. Production local topic inference remains an owner choice. The permanent off state has specified fallbacks. Video deployment review covers local `yt-dlp`, temporary storage, boost-tier limits and link fallback. Owner review also covers dossier consent and destructive import wording. The proposed transient role lookup and oversized settings export responses remain open for clarification.
