# Stage 14 — Topic tallies

See the [extension plan](../../implementation-plan-extensions.md#14-topic-tallies) and [dispatch instructions](../README.md). Drafted from `features/CIA-112-swift-rewrite` at `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0`. Record the tested integrated base and exact exclusive paths for each assignment at dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [14.1 Extend tally definitions and editing](14.1.md) | 14a | 9c |
| [14.2 Count by word or topic](14.2.md) | 14b | 10c, 13a–b, 14a |
| [14.3 Expose tally diagnostics](14.3.md) | 14c | 9a, 13a–b, 14a |

14a hands off the persisted definition and validation contract to 14b, 14c and 16b. 14b owns message counting and pipeline wiring. 14c owns diagnostic command wiring and takes the shared command files and tests after 14a. Verify exclusive paths against the integrated prerequisite revision. Assign any common scorer composition file to one writer before parallel work, and coordinate fixture catalog updates with its stage 18a owner. Stage 16d owns `topics.json.settings_files`.

Use 13a–b's extraction, scoring and model-state contracts. Agree on the readiness input for 14a's edit feedback at dispatch. 14a can implement and test that feedback against an injected state before 13b integrates. The owner decision on shipping real local inference remains open. Cover ready and unavailable modes offline with doubles, and preserve the permanent off fallback. Keep all scoring text on the host and never replay earlier messages when readiness changes.

Run the focused checks in each prompt, then run `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Report the tested revisions, named cases, outcomes, known baseline failures and outstanding owner decisions.
