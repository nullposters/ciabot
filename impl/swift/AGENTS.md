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

- Use at most eight concurrent feature workstreams. For delegated research, use `gpt-6.3-astra` with high reasoning effort. For other delegated work, use `gpt-6.2-sol` with xhigh reasoning effort. Each lead may assign up to three direct subagents within its feature, subject to the session's agent limits.
- Use at most four concurrent feature workstreams. Each lead may assign up to four direct subagents within its feature, subject to the session's agent limits. Follow the [code review and security scan instructions](#code-review-and-security-scans) for those assignments.
- Record the base commit, branch, worktree and exclusive paths for each writer. Give concurrent writers separate worktrees and have them work from `impl/swift/` within each one. Read-only researchers can share the same revision. Start writing assignments from a base that contains the Swift scaffold.
- Assign one owner to shared files such as `Package.swift`, `Package.resolved`, the gateway entry point and any common fixture loader. Agree on inputs, outputs and side effects before parallel work begins.
- Consolidate findings and assign one owner per fix. After integration run the package tests and report the base and integrated revisions, checks, outcomes and remaining gaps. For local commits use Conventional Commits, e.g. `feat(swift): handle shared matcher cases`.
- Prefer existing package commands and Swift Testing. Creating any project tool, including a one-off generator or script, requires explicit owner approval **before** generation. Put every approved tool in `impl/swift/Tools/` and keep it outside test targets, test discovery and the test execution path.

## Push approval

- Every push requires the owner's explicit permission for that push. Approval applies only to the commits and destination branch covered by the request. Follow-up commits, including CI fixes, need fresh permission.
- A request to patch issues and review again ends with a local review report. If the owner authorizes a push only if the review finds no blockers, finding a blocker ends that authorization. After fixing it, report the new review result and wait for fresh permission to push.
- When requesting permission, show the destination branch and the commit subjects that would be published. Rewriting published history requires explicit permission to force-push.
- Keep the [tracking PR #118](https://github.com/nullposters/ciabot/pull/118) open. Closing or merging it requires separate explicit approval from the owner.

## Code review and security scans

Use `gpt-6.3-astra` with `ultra` reasoning effort for both code reviews and security scans, including quick reviews. Match the scope to the request. For each finding, cite the affected code and explain the observable impact.
