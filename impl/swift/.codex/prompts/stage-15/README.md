# Stage 15 — Opt-in dossiers

See the [extension plan](../../implementation-plan-extensions.md#15-opt-in-dossiers) and [dispatch instructions](../README.md). Drafted at `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0`. Record the tested integrated base, branch, worktree and exclusive paths before each dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [15.1 Add enlistment, daily storage and expiry](15.1.md) | 15a | Stage entry for the store contract |
| [15.2 Classify interests and render the file](15.2.md) | 15b | 13b's scoring and state contract |
| [15.3 Record each eligible original](15.3.md) | 15c | 10c, 13a–b, 15a–b |
| [15.4 Expose consent, access and administration](15.4.md) | 15d | 9a, 10a, 13b, 15a–b |

15a and 15b can overlap once they agree on the aggregate and validation interfaces. 15a owns persistence and gives 15c a conditional recording operation tied to the current enlistment and 15d an enlisted count and window snapshot. 15b owns the interest catalog, shared validation and pure renderer. After both land, 15c owns gateway and message wiring and 15d owns command wiring. Give any shared adapter or startup file one owner at a time. Stage 16 consumes the settings validators and defaults. Stage 17 consumes the enlistment and daily aggregate schema and owns activity transfer. Coordinate discovery with 18a, the common fixture catalog owner.

Keep the production local model decision open. Cover ready and unavailable states offline and preserve permanent-off operation. Carry forward owner review of the enlist/view/forget wording and the proposed policy of withholding the affected result when a required role lookup fails transiently. See the [owner decisions](../../implementation-plan-extensions.md#decisions-review-and-blockers).

Run each focused check and then `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision with dummy credentials and an offline Discord transport. Report tested SHAs, named cases, outcomes and outstanding gaps or owner decisions.
