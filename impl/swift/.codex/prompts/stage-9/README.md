# Stage 9 — Command migration, FBI command names and word edits

Start from the merged Swift base with stages 1–8 integrated. These prompts were drafted against `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0` on `features/CIA-112-swift-rewrite`. The [extension plan](../../implementation-plan-extensions.md#9-command-migration-fbi-command-names-and-word-edits) names an earlier planning base. Record the actual revision containing each assignment's prerequisites before dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [9.1 Register two command roots](9.1.md) | 9a | Stage entry |
| [9.2 Implement a bulk trigger edit](9.2.md) | 9b | Stage entry |
| [9.3 Expose both word-edit changes](9.3.md) | 9c | 9a, 9b |
| [9.4 Use FBI command names in the Swift launch walkthrough](9.4.md) | 9d | 9a |

Start 9a and 9b in separate local worktrees using the [dispatch instructions](../README.md). The plan proposes `swift/9a-command-roots` and `swift/9b-bulk-words` in sibling worktrees `ciabot-9a` and `ciabot-9b`. 9a hands off the nested command routes and configured root naming. 9b hands off a pure bulk edit, the shared cap and a result that supports the command reply. 9c consumes both through the existing store transactions. Schedule a single owner for overlapping command sources and adapter tests in 9c and 9d. Running 9d after 9c is one way to hand off those paths.

Coordinate discovery with the 18a fixture catalog owner. Register `bulk_words.json` sections `max_words` and `cases` once the 9b runner exercises both. Keep uncovered fixture families visible. Later command stages build on the two roots and use the configured name in command references.

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Report the actual base and integrated SHAs, focused checks, named fixture results and any gaps. Distinguish regressions from the extension plan's measured fixture discovery and personal reaction failures and confirm what still reproduces at the assigned base. Use the [shared spec](../../../../../spec/SPEC.md) and [fixture catalog](../../../../../spec/cases/README.md). Leave the later [owner decisions](../../implementation-plan-extensions.md#decisions-review-and-blockers) open. None blocks stage 9.
