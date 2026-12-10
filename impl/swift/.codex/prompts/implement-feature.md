# Implement an assigned Swift feature

Start with the assigned substage, base SHA, branch, worktree, exclusive paths and acceptance checks. Work from `impl/swift/` in that worktree. Read [AGENTS.md](../../AGENTS.md) and the [implementation plan](../implementation-plan.md). Verify Swift behavior against the assigned [spec sections](../../../../spec/SPEC.md) and [shared cases](../../../../spec/cases/README.md). If they disagree, record the section, named case and observable difference for owner review before changing the affected behavior.

Implement the behavior through its Swift entry point. Add the assigned fixture coverage or focused regression tests. Use dummy values and simulated Discord responses for automated checks. Coordinate changes to shared files with their owner.

Run `swift test --force-resolved-versions`. Report the changed paths, fixture families exercised, outcomes, gaps and any local commit SHA. Leave the result in the assigned worktree for review.
