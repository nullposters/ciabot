# Stage 17 — Portable activity data (JSON)

Use the [extension plan](../../implementation-plan-extensions.md#17-portable-activity-data-json), [data file spec](../../../../../spec/SPEC.md#25-data-files) and [fixture contract](../../../../../spec/cases/README.md#data_filejson). The prompts were drafted against `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0`. Record a dispatch revision containing the tested prerequisites for each assignment.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [17.1 Encode and validate data files](17.1.md) | 17a | 15a’s settled dossier schema |
| [17.2 Snapshot and selectively replace activity](17.2.md) | 17b | 15a’s store, 16b’s transaction and preview contracts, 17a |
| [17.3 Deliver two-file export and data confirmation](17.3.md) | 17c | 15d, 16c, 17b |

17a supplies a typed, offline codec that distinguishes an omitted pause from explicit `null` and reports validation problems and ignored paths. 17b owns the store changes, consistent snapshot, read-only preview and atomic latest-state apply. 17c takes over export/import command and adapter wiring from 16c and uses its moderator confirmation flow. Agree on those interfaces and exclusive paths before dispatch. Hand the two exercised sections of `data_file.json` to the 18a fixture catalog owner as their runners land.

Owner review of consent and destructive-import wording remains open. Preview copy must make count replacement and clearing, dossier replacement and included activity legible. Export with dossiers must explain who should receive the activity file. The offline work can proceed while wording is under review.

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated stage revision. Report the named fixture outcomes and distinguish existing failures from regressions. Follow the [dispatch instructions](../README.md) for ownership and handoff.
