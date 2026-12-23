# Stage 19 · Swift sync assignments

Read the [plan and baseline](../../implementation-plan-sync.md), [Swift instructions](../../../AGENTS.md), [dispatch guide](../README.md) and [implementation prompt](../implement-feature.md). These are local assignments for [#211](https://github.com/nullposters/ciabot/issues/211). Start with **19a and 19b**. They can run independently. After integrating both, 19c and 19d can overlap. Run 19e–19i in order to hand off shared files cleanly.

| ID | Prompt | Requires | Deliverable |
| --- | --- | --- | --- |
| 19a | [19.1 Decode sync events and elect a bot](19.1.md) | Stage entry | Validated wire types, ordered results and all election cases |
| 19b | [19.2 Preserve dossier settings](19.2.md) | Stage entry | A settings round trip that preserves all dossier fields |
| 19c | [19.3 Apply changes durably](19.3.md) | 19a, 19b | SQLite apply path, full replacement and coverage of all three deferred sections |
| 19d | [19.4 Resolve Swift sync modes and validate the channel](19.4.md) | 19a, merged §13.7 | `CIABOT_SYNC_MODE` defaults, explicit `both` and shared channel validation |
| 19e | [19.5 Capture committed changes](19.5.md) | 19c | Local deduplication, change capture, batching and snapshot boundary |
| 19f | [19.6 Receive, catch up and send](19.6.md) | 19c–19e | Ordered Discord history and retryable delivery |
| 19g | [19.7 Elect before message intake](19.7.md) | 19a, 19d, 19f | Gateway lifecycle, presence fallback and action gating |
| 19h | [19.8 Serve the moderator push](19.8.md) | 19e–19g | One complete snapshot under the configured admin command |
| 19i | [19.9 Verify convergence and document setup](19.9.md) | Integrated 19a–19h | Offline integration evidence, operator guide and remaining gaps |

## Dispatch and ownership

Planning base `733ae00055cd1986b7b74ba772a4220a7bbaf88e` on `features/CIA-193-swift-sync` in `/Users/emily/Projects/shitposts/ciabot`. For assignment `19a`, propose local branch `swift/211-19a` and worktree `/private/tmp/ciabot-211-19a`. Substitute the exact lettered ID for each later assignment. These are proposed paths only. Record the actual base SHA with integrated prerequisites, branch, worktree and exclusive paths in the [dispatch header](../README.md#dispatch). Attach the prompt and stage README if the worktree lacks these drafts.

Work from `impl/swift/` in that checkout. Paths below use `Core` for `Sources/CIABotCore/`, `App` for `Sources/CIABot/`, `Tests` for `Tests/CIABotCoreTests/` and `Adapter` for `Tests/CIABotAdapterTests/`. New filenames and test suite names are proposals. Agree on the actual paths before writing.

- 19a owns package files. 19c alone moves `sync.json` (`acting`, `cases`) and `dossiers.json` (`settings_files`) from `deferred` to `covered` in `Tests/SharedFixtures.swift` once the runners from 19a–19c pass.
- 19b hands settings to 19c. 19c hands transaction helpers to 19e. 19d shares the channel check from `App/DiscordSyncRoles.swift` with 19f, then hands off the adapter for download limits. 19g owns the gateway entry point and event stream. 19h takes the entry point only if command injection requires it.
- The [merged observer](../../../Sources/CIABot/DiscordSyncRoles.swift) already implements §13.7. Preserve the role-only default for existing #202 environments. Use the [mode table](../../implementation-plan-sync.md#configuration-and-observer-compatibility) and [passive rollout](../../implementation-plan-sync.md#initial-swift-rollout) for #211. Use the [planning prompt](../plan-feature.md) for any change to the shared contract. Keep Go, Python, shared spec and fixture data read-only.

## Checks for every prompt

Use the [spec](../../../../../spec/SPEC.md) and [fixture catalog](../../../../../spec/cases/README.md) at the tested revision. Run the focus filter in each prompt with `swift test --force-resolved-versions --filter '<filter>'`. Confirm it actually ran the expected tests. Then run `swift test --force-resolved-versions` from `impl/swift/`. Use Swift Testing, simulated Discord responses, temporary databases and dummy inputs. Do not read the operator's environment file or database.

Report the base and integrated revisions, changed paths, named cases, exact commands, failures relative to baseline and outstanding decisions. Record any spec conflict with the section and case. Leave the work local for review.
