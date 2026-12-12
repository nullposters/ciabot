# CIABot on Elide

This directory runs the Python bot on the Elide `1.7.0+20261205` nightly. The `ciabot` symlink points to the package in `../python`. Both runtimes use the same Discord commands, SQLite schema, unit tests and shared spec cases.

## Setup

Install mise and the system development headers and linker. On Debian or Ubuntu, `build-essential` provides them. On Apple Silicon macOS, install the Xcode Command Line Tools. Run these commands from the repository root.

```sh
cd impl/elide
mise trust
mise install
mise run setup
mise run check
```

Setup installs Elide's Python component, builds the `audioop-lts` wheel that discord.py imports on Python 3.13, and uses Elide's uv to install the bot and pytest. Setup compiles the upstream source with `elide cc` and the nightly's GraalPy headers. Elide keeps this project's packages under `.dev/dependencies/pypi/site-packages`.

The individual checks are `mise run lint` (Ruff lint and format), `mise run types` (ty on the bot package) and `mise run test` (pytest on Elide). The tests use Discord test doubles and require no token.

## When Elide fails

The Elide checks in CI are advisory: a failure shows as a warning and never blocks a PR. The bot
targets CPython, so `impl/python`'s own checks (CI python) are the ones that count.

If code passes CI python but fails on Elide, that's an Elide bug. Report it to Elide at
<https://github.com/elide-dev/elide/issues> with the job's log, and don't change the bot to work
around it. If CI python fails too, fix the code first.

## Run the bot

From `impl/elide`, copy the shared configuration template and set `CIABOT_TOKEN` in the copy. Enable the Message Content Intent for your Discord application.

```sh
cp ../python/.env.template .env
# Edit .env with your bot's token, then start it.
mise run run
```

The bot reads this directory's `.env` and defaults to `data/ciabot.db`. Set `CIABOT_DB` to select another database. The Elide setup includes the text bot. The optional FastEmbed topic model depends on native packages including ONNX Runtime. Use `CIABOT_TOPIC_MODEL=off` in `.env` to disable the model loader on this runtime.

See the [shared bot guide](../python/README.md) for Discord permissions and commands, and [Elide's Python package guide](https://elide.help/docs/python-packages) for details on the project environment.
