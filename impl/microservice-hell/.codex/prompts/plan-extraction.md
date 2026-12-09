# Plan the next extraction

Read `AGENTS.md`, `.codex/go-feature-inventory.md`, the relevant Go source, and the current shared spec and fixtures. Record the exact Go and spec commit used. Identify behavior added since the inventory baseline and check how it affects the proposed boundaries.

Choose up to two module assignments. For each, identify the existing Go behavior, inputs and outputs, data and side-effect ownership, dependencies on other services, and the fixture cases or integration checks that prove parity. Resolve shared contracts before assigning parallel changes. Include retry, duplicate delivery, and partial failure where they can affect Discord behavior or durable state.

For each assignment provide its base SHA, allowed paths, and deterministic validation commands. Follow `AGENTS.md` for model, concurrency, worktree isolation, and integration. Save planning artifacts under `.codex/`. Keep the session at planning scope until implementation is authorized.
