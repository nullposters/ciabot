# Implement an assigned service

Use this prompt for an authorized implementation assignment. Fill in the module, base SHA, branch and worktree, exclusive write paths, agreed contract, and validation commands.

Read `AGENTS.md` in your worktree and review the assigned boundary in `.codex/go-feature-inventory.md`. Compare the normal Go entry points, tests, and shared spec cases before changing anything. Implement the assigned boundary and preserve behavior across retries and concurrent requests where applicable. Coordinate any shared-contract change with its assigned owner.

Run the assigned checks and commit with a meaningful Conventional Commit message. Report the commit SHA, changed paths, checks and outcomes, and any contract or integration issues for the lead to consolidate. Keep Codex notes under `.codex/` in this implementation.
