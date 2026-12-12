# Stage 11 — Random-word redaction

Drafted against `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0` on `features/CIA-112-swift-rewrite`. Use the [extension plan](../../implementation-plan-extensions.md#11-random-word-redaction) for dependencies and the [dispatch instructions](../README.md#dispatch) to record the actual integrated base, local branch, worktree and exclusive paths for each writer.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [11.1 Select and render random words](11.1.md) | 11a | Swift base |
| [11.2 Store and expose random chances](11.2.md) | 11b | Integrated 9a command roots |
| [11.3 Deliver random cover-ups](11.3.md) | 11c | Integrated 10c eligibility and 11a–b |

11a supplies the pure redaction entry point and ordered unmasked scalar spans. 11b supplies the two persisted integers. 11c passes the current settings and original content through 10c's redaction gate into the existing replay path. 11a and 11b can overlap once 9a lands and their paths have exclusive owners. Coordinate shared settings and command files with stages 9–10, and pipeline files with stages 10 and 12.

Coordinate the catalog entry for `random_redact.json` with the single 18a fixture catalog owner after both `cases` and `default_chances` are exercised. Keep discovery failures visible for fixture families still awaiting coverage. Stage 13a consumes the word spans, 13c builds keyword delivery on 11c, and 16b consumes 11b's settings. The owner's production topic model decision stays with 13b. Stage 11 uses ordinary words.

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated stage revision. Report named fixture outcomes, base and integrated SHAs and remaining gaps. Separate failures already present on the assigned base from stage regressions.
