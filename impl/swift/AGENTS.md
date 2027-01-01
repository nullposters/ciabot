# Swift bot agent instructions

## Working directory and scope

Use `impl/swift/` as the working directory in every checkout of this branch. Keep edits inside this directory. The [shared spec](../../spec/SPEC.md) defines observable behavior and the [fixture catalog](../../spec/cases/README.md) defines the shared checks. Treat both and the [contribution guidelines](../../CONTRIBUTING.md) as read-only. Track the rewrite under [issue #112](https://github.com/nullposters/ciabot/issues/112).

Keep implementation plans and project notes in [.codex/](.codex/). Follow the stage dependencies in the [Swift implementation plan](.codex/implementation-plan.md). Use the [planning prompt](.codex/prompts/plan-feature.md) and [implementation prompt](.codex/prompts/implement-feature.md) for assignments.

## Package conventions

- Use Swift Package Manager. The executable in `Sources/CIABot/` owns the DiscordBM connection, event handling and Discord API calls. Keep logic that can run offline in `Sources/CIABotCore/` and exercise it with Swift Testing in `Tests/CIABotCoreTests/`.
- Run `swift test --force-resolved-versions` from this directory to match the [checks-only workflow](../../.github/workflows/swift.yml). CI uses Swift 6.4.2 on Linux. Preserve the macOS platform declared in `Package.swift`. Keep `Package.resolved` in sync with intentional dependency changes.
- Read shared cases directly from `../../spec/cases/`. Report each case by name. A missing fixture or a mismatch must fail its runner.
- Tests run offline from Discord with dummy credentials. For a live check, use the owner's test application and test server as described in the [README](README.md). Follow spec §2.1 for process configuration. Keep tokens and webhook credentials out of logs, prompts, commits and review output.

## Agent assignments and integration

- Use at most eight concurrent feature workstreams. For delegated Swift work in a session started from `impl/swift/`, select [`swift_researcher`](.codex/agents/swift-researcher.toml), [`swift_implementer`](.codex/agents/swift-implementer.toml), or [`swift_reviewer`](.codex/agents/swift-reviewer.toml) to match the assignment.
- Record the base commit, branch, worktree and exclusive paths for each writer. Give concurrent writers separate worktrees and have them work from `impl/swift/` within each one. Read-only researchers can share the same revision. Start writing assignments from a base that contains the Swift scaffold.
- Assign one owner to shared files such as `Package.swift`, `Package.resolved`, the gateway entry point and any common fixture loader. Agree on inputs, outputs and side effects before parallel work begins.
- Consolidate findings and assign one owner per fix. After integration run the package tests and report the base and integrated revisions, checks, outcomes and remaining gaps. For local commits use Conventional Commits, e.g. `feat(swift): handle shared matcher cases`.
- Prefer existing package commands and Swift Testing. Creating any project tool, including a one-off generator or script, requires explicit owner approval **before** generation. Put every approved tool in `impl/swift/Tools/` and keep it outside test targets, test discovery and the test execution path.

For a comprehensive local Swift review, use the [`$deep-code-review` skill](../../.agents/skills/deep-code-review/SKILL.md).

## Push approval

- Every push requires the owner's explicit permission for that push. Approval applies only to the commits and destination branch covered by the request. Follow-up commits, including CI fixes, need fresh permission.
- A request to patch issues and review again ends with a local review report. If the owner authorizes a push only if the review finds no blockers, finding a blocker ends that authorization. After fixing it, report the new review result and wait for fresh permission to push.
- When requesting permission, show the destination branch and the commit subjects that would be published. Rewriting published history requires explicit permission to force-push.
- Keep the [tracking PR #118](https://github.com/nullposters/ciabot/pull/118) open. Closing or merging it requires separate explicit approval from the owner.

## Code Review Rules

- For gateway replay and sync changes, check reconnect and retry paths for dropped or reordered state updates and repeated Discord side effects.
- For changes to shared storage operations, check that SQLite and PostgreSQL preserve the expected state after a partial failure or retry.
- For shared fixture runner changes, flag any path that passes with a missing required case or a mismatched result.
