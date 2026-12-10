# Microservice Hell agent instructions

## Scope

- Use `impl/microservice-hell/` as the working directory in each checkout. Limit edits to this directory and its checks-only CI workflow at `.github/workflows/microservice-hell.yml` in the repository root.
- Use `../go/` as the implementation reference and `../../spec/SPEC.md` and `../../spec/cases/` as the shared behavior contract.
- Store Codex project notes, plans, and other Codex artifacts in this directory's `.codex/`. Store reusable prompts in `.codex/prompts/`.
- Track the project under [issue #78](https://github.com/nullposters/ciabot/issues/78). Use the [Cloudflare implementation plan](.codex/cloudflare-implementation-plan.md) for the owner-operated Workers deployment with its own Discord application. Follow the repository's [community implementation and deployment rules](../../CONTRIBUTING.md).

## Agents and worktrees

- Run at most two module workstreams concurrently.
- Assign all research tasks, including research delegated to subagents, to `gpt-6.2-astra` with `high` reasoning effort. Use `gpt-6.2-sol` with `high` reasoning effort for all other work.
- Each agent may delegate to up to three direct subagents. Keep their work within the parent module's assignment and count that assignment as one of the two active workstreams. Respect the runtime's agent limits.
- Pin a base commit and assign each writing agent an exclusive set of paths. Give every agent making concurrent changes its own Git worktree, including writing subagents. Read-only agents can share the same immutable commit.
- Record the base SHA, worktree, branch, and owned paths with each assignment. Coordinate changes to shared contracts, integration files, and validation scripts through one writer. Finish or reassign an overlapping task before another agent edits its files.
- Use meaningful Conventional Commit messages with a type and scope, for example `docs(microservice-hell): inventory Go bot capabilities`.

## Integration and verification

- Prefer deterministic lint, test, and conformance commands or scripts for repeatable checks. Use agents to interpret failures and make fixes.
- Consolidate lint, test, and review findings before delegating remediation. Give each fix a single owner.
- Rerun validation on the integration branch after every merge. Report the base and integrated commit SHAs, checks run, and any gaps in verification.
- Verify behavior against the shared fixtures and add coverage for distributed failure modes where they affect the contract. Use a separate Discord application and test server for live checks.
