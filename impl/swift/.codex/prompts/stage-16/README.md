# Stage 16 — Portable settings (TOML)

See the [extension plan](../../implementation-plan-extensions.md#16-portable-settings-toml) and [dispatch instructions](../README.md). Drafted from `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0`. Record the tested integrated base, branch, worktree and exact exclusive paths at dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [16.1 Implement the settings codec](16.1.md) | 16a | Stage entry for parser and typed document work |
| [16.2 Plan and atomically apply a settings import](16.2.md) | 16b | 9b, 10a, 11b, 12a, 12d, 13c, 14a, 15a, 15b, 16a |
| [16.3 Serve export and import interactions](16.3.md) | 16c | 9a, 16a, 16b |
| [16.4 Verify portability](16.4.md) | 16d | 16a–c |

16a owns the manifest and lockfile if a parser dependency is needed. Agree on the typed document, diagnostics and export inputs before 16b binds the codec to integrated settings and tally definitions. 16b owns the store and hands off a consistent export snapshot, a read-only preview and a latest-state apply result. 16c owns command and component wiring. Component design can start early. Reserve JSON dispatch and reusable confirmation for stage 17. Coordinate fixture catalog changes with 18a's owner.

Review the moderator preview wording with the owner before release, especially deletions and loss of associated counts. The plan proposes refusing an encoded export above 256 KiB and reporting its actual byte size. The spec leaves the export response open. Parser selection belongs to 16a. The open choices about production topic inference and video provisioning need no live services for Stage 16 acceptance.

Run each focused check and then `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Report the tested revisions, named cases, outcomes, known baseline failures and outstanding decisions.
