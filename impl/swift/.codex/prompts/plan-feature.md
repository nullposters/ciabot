# Plan a Swift feature

Work from `impl/swift/`. Read [AGENTS.md](../../AGENTS.md) and the [implementation plan](../implementation-plan.md). Record the current base SHA, stage and substage. At that revision, compare the assigned [spec sections](../../../../spec/SPEC.md) and [shared cases](../../../../spec/cases/README.md) with the Swift sources and tests. Verify that the prerequisites have landed locally before scheduling a writer.

Plan up to two independent assignments. For each, name the observable behavior, owning Swift target, exclusive paths, dependencies, fixture files and command that will prove it works. Identify shared types or files that need one owner. For Discord or storage changes, specify how to exercise failures offline. Record the proposed worktree and branch for each writer. Keep a planning-only assignment at the design stage.
