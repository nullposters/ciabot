# Stage 13 — Topics and keyword redaction

Follow the [extended implementation plan](../../implementation-plan-extensions.md#13-topics-and-keyword-redaction) and the [dispatch instructions](../README.md#dispatch). Drafted against `b80df31fa296cd4e8fc817aa0cafc3af11eb64d0` on `features/CIA-112-swift-rewrite`. Record the exact tested prerequisite revision, branch, worktree and exclusive paths before dispatch.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [13.1 Find plain text and candidate spans](13.1.md) | 13a | 11a |
| [13.2 Supply topic scoring and model state](13.2.md) | 13b | Stage entry for state and scoring contracts. Use 13a's agreed inputs and verify with its integrated output. |
| [13.3 Integrate keyword mode](13.3.md) | 13c | 11c, 13a, 13b. Use the integrated command surface from 9a and policy gates from 10c, plus the settings and selection work from 11a–b that 11c consumes. |

13a hands off original scalar spans, joined plain text and its unmasked word count, and candidates in first-seen order. 13b hands off model state, keyword ranking and topic scoring. Agree on these inputs before parallel work. Give 13c the shared settings, commands, gateway composition and pipeline files after prior writers hand them off. Coordinate fixture discovery with the owner of `SharedFixtures.swift` under 18a.

The owner still needs to decide whether to ship real local inference. The proposed backend is optional and compatible with `all-MiniLM-L6-v2`. The checkout contains no model assets. A permanent `off` provider is spec-compliant and lets the state contract, deterministic ready-path tests and integrations proceed. It gives ordinary random words, word-only tallies and unscored dossier interests. Keep the decision open for production inference.

Stage 14 owns topic tally definitions, counting and diagnostics. Stage 15 owns dossier recording and interest classification. Stage 16 owns TOML portability, including `topics.json.settings_files`. Register stage 13's exercised sections of [topics.json](../../../../../spec/cases/topics.json) with the catalog owner and keep the outstanding sections visible.

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated revision. Report the base and integrated SHAs, named fixture results, adapter checks, failures relative to the entry baseline, model disposition and any unverified platform checks. Keep the work local.
