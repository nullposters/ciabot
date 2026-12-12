# Swift prompt readiness review

The 24 numbered assignments cover all eight stages of the [implementation plan](implementation-plan.md). Start 1.1 and 2.1 in separate worktrees from the reviewed local branch. One lead and two writers fit the concurrency limit.

## Findings after revision

| Prior finding | Resolution and evidence required during implementation |
| --- | --- |
| Worktrees branched from the scaffold lacked the assignment files. | The dispatch instructions select a revision containing the prompts and verify the assigned file in Git. For older bases the lead supplies the full prompt, prerequisites and shared instructions directly. [Dispatch](prompts/README.md) |
| The 6.2 exit check used the deletion API assigned to 6.3. | In 6.2, reopen a preloaded guild with zero tallies. In 6.3, delete the seeded tally through the public API, reopen and observe the guild again. [6.2](prompts/stage-6/6.2.md) · [6.3](prompts/stage-6/6.3.md) |
| Parallel command writers could implement different duration parsers. | 7.1 delivers one tested parser before both handlers start. Pause and cooldown have separate limits and special values. Both handlers test compound input. [7.1](prompts/stage-7/7.1.md) · [7.2](prompts/stage-7/7.2.md) · [7.3](prompts/stage-7/7.3.md) |
| Core-only tests could pass with an incorrectly wired Discord adapter. | 7.4 owns the adapter test target and records production DiscordBM requests at its three send methods. Stage 8 reuses the recorder for thread routing, mention suppression, deletes and follow-up targets. [7.4](prompts/stage-7/7.4.md) · [8.2](prompts/stage-8/8.2.md) · [8.3](prompts/stage-8/8.3.md) |
| A failed rollback could trigger a second replay. | The delivery result distinguishes failed cleanup and retains both IDs for diagnostics. The pipeline preserves the tally credit and stops further delivery that depends on a confirmed survivor. The acceptance case asserts one replay post, two failed deletes and zero fallback posts or stickers. [8.2](prompts/stage-8/8.2.md) · [8.3](prompts/stage-8/8.3.md) |

## Package dependencies

| Assignments reviewed | Required components |
| --- | --- |
| 1.1–1.2, 2.1–2.3, 3.1–3.2 | The scaffold already uses Foundation, Swift Testing and DiscordBM. Environment parsing, fixture decoding, Unicode scalar processing and replay formatting fit these components and the standard library. |
| 4.1–4.3, 5.1–5.3 | The standard library covers tally ranking, emoji rules and bounded random draws. Foundation and the stage 2 matcher cover link parsing and replacement. |
| 6.1–6.3 | 6.1 tests Codable records in memory. **6.2 introduces SQLiteNIO 1.13.2** and owns both the manifest and lockfile. 6.3 reuses the same database. The release embeds SQLite, including its build inputs for macOS and Linux. [Tagged manifest](https://github.com/vapor/sqlite-nio/blob/1.13.2/Package.swift) · [Release](https://github.com/vapor/sqlite-nio/releases/tag/1.13.2) |
| 7.1–7.4, 8.1–8.4 | The database and DiscordBM cover these stages. The adapter recorder is a local Swift Testing target. DiscordBM 1.16.2 already provides the injectable client and request types. [DiscordClient at the scaffold pin](https://github.com/DiscordBM/DiscordBM/blob/1.16.2/Sources/DiscordHTTP/DiscordClient.swift) |

Go opens SQLite with the pure-Go `modernc.org/sqlite` driver. Python imports its standard-library `sqlite3` module. Both use on-disk transactions for durable guild state. [Go store](../../go/internal/store/store.go) · [Python store](../../python/ciabot/store.py)

SQLiteNIO requests SwiftNIO 2.101.3 or later in the 2.x series and Swift Log 1.14.0 or later in the 1.x series. The scaffold already pins 2.106.0 and 1.18.0 respectively. Its Swift 6.1 manifest and macOS 10.15 minimum also fit this project. This is a manifest compatibility check. Stage 6.2 resolves the package and verifies real database transactions on macOS and Linux. [Scaffold lockfile](../Package.resolved) · [SQLiteNIO manifest](https://github.com/vapor/sqlite-nio/blob/1.13.2/Package.swift)

The review found no further prompt blocker. Each plan ID has one numbered assignment, every shared JSON family is assigned, and the substage prerequisites form an acyclic graph. The Linux store and Discord adapter checks belong to their implementation stages.
