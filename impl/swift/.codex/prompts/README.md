# Swift rewrite assignments

Use these prompts to implement issue #112 from a local revision containing these prompts and the Swift scaffold at `033b9a951e0d89618257a33a8bcbe18bb917a710`. Start with **1a and 2a**. The first produces startup settings that can be validated before opening a connection. The second produces the named fixture loader that later stages use to prove conformance.

## Stages

Each stage folder contains a README and one file per assignment. Numeric filenames follow the other rewrite’s layout. The stage tables include the corresponding lettered IDs from the Swift implementation plan.

| Stage | Entry |
| --- | --- |
| [1. Process configuration](stage-1/README.md) | Swift scaffold. May run alongside stage 2. |
| [2. Unicode matching and URL detection](stage-2/README.md) | Swift scaffold. May run alongside stage 1. |
| [3. Redaction and replay text](stage-3/README.md) | Integrated stages 1 and 2. |
| [4. Tallies, leaderboards and reactions](stage-4/README.md) | Integrated matcher from stage 2. Scheduled after stage 3. |
| [5. Embed fixes and tracking](stage-5/README.md) | Integrated matcher from stage 2. Scheduled after stage 4. |
| [6. Durable guild state](stage-6/README.md) | Integrated stages 1–5. |
| [7. Slash commands and registration](stage-7/README.md) | Integrated stages 1 and 6, including the rules used by the store. |
| [8. Gateway delivery and conformance](stage-8/README.md) | Integrated stages 1–7. |
| [9. Command migration, FBI command names and word edits](stage-9/README.md) | Merged Swift base. Start with 9a and 9b. |
| [10. Feature switches, exclusions and reactions](stage-10/README.md) | Policy and reaction selection can start on the merged base. Command wiring needs 9a. |
| [11. Random-word redaction](stage-11/README.md) | Word selection can start on the merged base. Delivery needs 10c. |
| [12. Video uploads and tracking stickers](stage-12/README.md) | Link and fetch work can start early. Delivery needs 10c. |
| [13. Topics and keyword redaction](stage-13/README.md) | Scoring contracts can start early. Plain text needs 11a and keyword delivery needs 11c. |
| [14. Topic tallies](stage-14/README.md) | Tally editing builds on stage 9. Counting and diagnostics use stage 13 scoring. |
| [15. Opt-in dossiers](stage-15/README.md) | Storage can start early. Recording and viewing need policy and model contracts from stages 10 and 13. |
| [16. Portable settings (TOML)](stage-16/README.md) | Codec and component design can start early. Full import and export need the settings and definitions from stages 9–15. |
| [17. Portable activity data (JSON)](stage-17/README.md) | Codec work needs the dossier schema. Apply and delivery build on stages 15 and 16. |
| [18. Integrated conformance](stage-18/README.md) | Register fixture coverage as features land. Close after stages 9–17 integrate. |
| [19. Shared server sync and message election](stage-19/README.md) | [Swift #211](https://github.com/nullposters/ciabot/issues/211). See the [sync plan](../implementation-plan-sync.md) and [local verification report](../sync-verification.md). |

For stages 9–18, use the [extension plan](../implementation-plan-extensions.md) and the prerequisites in each stage README. Record the exact revision containing the prerequisites before dispatch.

For PostgreSQL support, see the [Stage 20 plan](../implementation-plan-postgresql.md) and [initial assignments](stage-20/README.md).

## Dispatch

Record the base from the integration branch and check that `git show <base>:impl/swift/.codex/prompts/stage-N/N.M.md` displays the assigned prompt before creating its worktree. For an older implementation base that lacks the prompt, attach the complete numbered prompt, stage prerequisites and shared instructions from the reviewed revision to the assignment. Give each writer the [implementation prompt](implement-feature.md), the numbered assignment file, and a filled-in header. Assignment paths are relative to `impl/swift/`. For the proposed new files, `Core` means `Sources/CIABotCore/`, `App` means `Sources/CIABot/`, and `Tests` means `Tests/CIABotCoreTests/`. Reuse existing files where appropriate and settle exact paths before dispatch. Use the [planning prompt](plan-feature.md) if a handoff needs design work.

    Assignment ID and outcome:
    Base SHA containing tested prerequisites:
    Local branch and separate worktree:
    Exclusive source, test and documentation paths:
    APIs consumed or provided, including side effects:
    Spec sections, fixture sections and acceptance checks:

Use one lead and at most two active writers, three active agents total including any reviewer or researcher. Designate one owner for each shared file. See [AGENTS.md](../../AGENTS.md) for the local worktree, tool and publication rules.

### Dispatch order for stages 1–8

During stages 1 and 2, give one writer each stage. They can continue in their own worktrees. Later, two writers may take independent assignments within the active stage as shown below. The 2a writer owns the fixture loader, 1b owns the startup entry point initially, 8a takes it for gateway wiring, and any manifest or lockfile edit has one named owner.

| Stage | Dispatch order |
| --- | --- |
| 1 and 2 | Writer A takes 1a → 1b. Writer B takes 2a → 2b → 2c. If stage 1 finishes early, 2b can run alongside 2a in disjoint files. Integrate both stages before starting 3. |
| 3 | 3a and 3b can run together. |
| 4 | 4a, then 4b and 4c can run together. |
| 5 | 5a and 5b can run together, then 5c. |
| 6 | 6a → 6b → 6c. |
| 7 | 7a, then 7b and 7c can run together, then 7d. |
| 8 | 8a and 8b can run together using the input and result ownership in the [stage 8 instructions](stage-8/README.md). Integrate both before 8c, then run 8d. |

For every assignment, use the [spec](../../../../spec/SPEC.md), including planned behavior, and [fixture catalog](../../../../spec/cases/README.md) at the assigned revision. Read fixtures directly from the checkout. Use Swift Testing with dummy credentials, a temporary store or simulated Discord responses as needed. Run `swift test --force-resolved-versions` from the Swift package. Report changed paths, named cases or failure scenarios exercised, results, local revision and gaps. The lead repeats the check on the integrated stage revision before handing it off. The [implementation plan](../implementation-plan.md) records the local Swift Testing plug-in workaround.
