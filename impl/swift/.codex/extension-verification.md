# Swift stages 9–18 verification

All four writers started at `f07b470c84eb1610a44316c92778b946fb9dc435` for [issue #112](https://github.com/nullposters/ciabot/issues/112). The [extension plan](implementation-plan-extensions.md) defines the scope. The integrated code and tests are at `abb6f7c616a1c6a404ee7c30869396aae032ce59`.

## Parallel work

Each writer worked in `impl/swift/` under the indicated checkout. Test ownership followed the corresponding source files. Prerequisite commits were copied across worktrees as features became available.

| Branch | Checkout | Exclusive work during parallel development |
| --- | --- | --- |
| `features/CIA-112-swift-rewrite` | Primary checkout | Package and lockfile, gateway, message policy and delivery, embed rules and media, personal reactions, TOML settings, transfer interactions, shared fixture catalog and integration |
| `swift/9a-command-roots` | `/private/tmp/ciabot-9a` | Command definitions, dispatch and Discord command adapter, tally definitions, dossier commands and interests, queued gateway tests and initial launch walkthrough |
| `swift/9b-bulk-words` | `/private/tmp/ciabot-9b` | Guild settings and SQLite store, bulk word and exclusion policy, dossier storage, JSON activity files and transaction tests |
| `swift/11a-random` | `/private/tmp/ciabot-11a` | Redaction and spans, topic text and scoring, local model process, tally matching, dossier rendering and pipeline tests |

## Checks

The planning baseline had seven files outside discovery, five failing personal reaction cases and missing assertions on embed uploads. The integrated catalog now checks all 16 JSON files and their top-level sections. Tests use the shared files directly, temporary SQLite databases and recorded Discord calls.

On arm64 macOS 27.0.1 with Apple Swift 6.4.2, the package retains its macOS 14 deployment target. The Command Line Tools installation needed the Swift Testing plug-in path. From `impl/swift/` the build and test command was

```sh
swift test --force-resolved-versions -Xswiftc -plugin-path -Xswiftc /Library/Developer/CommandLineTools/usr/lib/swift/host/plugins/testing
```

The [runtime instructions](../README.md#optional-local-topics) describe how to provide the executable and model separately. The real-model run used `CIABOT_TEST_TOPIC_EXECUTABLE` and `CIABOT_TEST_TOPIC_MODEL` with a CPU build of llama.cpp and `all-MiniLM-L6-v2-ggml-model-f16.gguf` (SHA-256 `797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662`). No model files are part of the checkout.

- With assets, all 195 core tests and 70 Discord adapter tests passed. The offline encoder loaded, reached ready, ranked a kitten message closer to pets than space, selected a keyword and returned scores for an 850-word input after the context-limit retry.
- With both test paths unset, `swift test --force-resolved-versions --skip-build` on the same binaries passed with only `realEmbeddings` skipped.
- A focused run before the final fixture naming change passed six core and twelve adapter tests. These covered queued thread edits, role lookup, replay and reaction targets, mixed media delivery, cooldowns, rollback, concurrent credits, migration between bots, consent changes during inference and changes in model readiness.
- `git diff --check` passed from the base through integration.

## Before release

- The Linux Swift 6.4.2 Noble container and macOS 14 runtime were unavailable locally. The macOS check above used the declared deployment target.
- The local `yt-dlp` executable reported version 2026.08.19. Process limits and link fallback were tested offline. Verify a real supported video and its upload in the deployment environment. No live Discord or media requests were part of these checks.
- Review the [dossier disclosures](../Sources/CIABotCore/DossierCommands.swift) and [moderator transfer previews](../Sources/CIABot/SettingsTransfer.swift) before release. Previews expire in ten minutes. Transient membership lookup failures withhold the affected results. Settings exports exceeding 256 KiB report the size and are refused.
