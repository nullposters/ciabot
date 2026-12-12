# Contributing

We're happy to take contributions: features and fixes for the Go bot, or a whole rewrite of the bot
in your favorite language (or architecture).

## Layout

Every implementation lives on `main` in its own folder. There are no long-lived implementation
branches.

| Path | What |
|---|---|
| `impl/go/` | The mainline Go implementation. The only one that ships to the production bot. |
| `impl/<name>/` | Community rewrites, e.g. `impl/python/`, `impl/microservice-hell/`. |
| `spec/SPEC.md` | The behavior contract every implementation follows. |
| `spec/cases/` | Shared test cases every implementation must pass. The format is in [spec/cases/README.md](spec/cases/README.md). |
| `docs/` | Design notes. |
| `.github/` | CI workflows, CODEOWNERS, Dependabot. |

## Working on impl/go

1. Branch off `main`, or fork the repo and branch off `main` in your fork.
2. Make your change. From `impl/go`, run the checks CI runs:

   ```sh
   gofmt -l .
   go vet ./...
   go test ./...
   ```

3. Open a PR to `main`. Build, run and configuration details are in [impl/go/README.md](impl/go/README.md).

## Starting a new rewrite

1. Pick a folder under `impl/`. If there's already a stub (like `impl/python/`), open an issue to
   claim it; otherwise open an issue proposing your new one. The maintainer adds you to
   [CODEOWNERS](.github/CODEOWNERS) for that folder.
2. Copy `.github/workflows/impl-template.yml.example` to `.github/workflows/<name>.yml` and fill it
   in for your language. Keep the rules in its header comment (GitHub-hosted runners, read-only
   token, no secrets, SHA-pinned actions, no deploy steps).
3. Implement [spec/SPEC.md](spec/SPEC.md).
4. Make your test runner read every case in [spec/cases/](spec/cases/) and fail on any mismatch.
   Passing every case is what "complete" means for an implementation.

## Testing against Discord

Use your OWN Discord application and token, in your own test server. Never the production bot's.

1. Create an application in the [Developer Portal](https://discord.com/developers/applications),
   add a bot user, switch on the **Message Content Intent** on the **Bot** tab, and copy the token.
2. Create a Discord server of your own and invite your bot to it.
3. Put the token in a `.env` file in your implementation's folder. `.env` is gitignored.

Never commit a token, paste one in an issue, PR or chat, or share it with anyone. If a token leaks,
reset it in the Developer Portal right away. Unit tests and the spec cases must not need a token,
and CI has no secrets.

### Go dev setup

For `impl/go`, with the personal test bot from the steps above:

1. When you invite the bot (Developer Portal, **OAuth2** > **URL Generator**), tick the `bot` and
   `applications.commands` scopes so it can register slash commands in your server.
2. In `impl/go`, copy `.env.example` to `.env` and set `DISCORD_TOKEN` to your test bot's token.
3. Set `CIABOT_DEV_GUILD_ID` to your test server's ID (in Discord, turn on **Developer Mode** under
   **Settings** > **Advanced**, then right-click the server and **Copy Server ID**). The bot then
   registers its slash commands in that one server, where they show up right away. Without it they
   are registered globally, which can take a while to appear.
4. Run it as shown in "Run locally" in [impl/go/README.md](impl/go/README.md). The bot reads its
   settings from the environment, not from `.env` itself; the README shows how to load the file.

Switching back to global mode is safe: when the bot starts without `CIABOT_DEV_GUILD_ID`, it
removes the server-only commands that dev mode left in each server it's in, so your commands don't
show up twice.

## Changing behavior

The spec is the source of truth for what the bot does. A PR that changes behavior updates
[spec/SPEC.md](spec/SPEC.md) and the cases in [spec/cases/](spec/cases/) in the same PR, along with
the `impl/go` change. Other implementations catch up in their own PRs.

## Reviews

- Elide checks run on pull requests and pushes to `main` that touch the Elide project, the shared Python bot, the spec, or their Elide CI workflows. Run `mise run check` from `impl/elide` to reproduce them locally.
  They're advisory: a failure shows as a warning and never blocks a merge. Code that passes CI python but
  fails on Elide is an Elide bug: report it at https://github.com/elide-dev/elide/issues instead of
  working around it in the bot.
- Every PR needs one human approval before it merges. Claude or other bot review comments are
  welcome, but they don't count as an approval.
- Code owners are requested automatically and review the folders they own (see
  [.github/CODEOWNERS](.github/CODEOWNERS)).
- CI must be green.

The repository settings that enforce these rules (the `main` ruleset, Actions permissions) are
listed in [docs/REPO-SETTINGS.md](docs/REPO-SETTINGS.md). The maintainer applies them by hand.

## Releases and deploys

Only `impl/go` ships to the production bot. A merged change gets there in three steps, and only the
second one needs a person:

1. **CI builds a release.** When a change to `impl/go` or `spec/` merges to `main`, the
   [release workflow](.github/workflows/release.yml) runs the same checks as PR CI, builds a static
   `linux/amd64` binary with its SHA-256, attaches a GitHub build provenance attestation and
   publishes it as an *unsigned* pre-release `r<N>`. It holds no secrets and deploys nothing.
2. **The maintainer signs it.** Running `impl/go/scripts/sign-release r<N>` on their own machine
   checks the checksum and the attestation, signs the binary with a minisign key that never leaves
   that machine, and uploads the signature. Signing is the deploy approval.
3. **Hosts pull signed releases only.** The updater on a host checks for new releases over
   outbound HTTPS and installs one only if its signature verifies against the pinned public key (committed as
   `impl/go/deploy/minisign.pub`). Unsigned releases are skipped. Nothing connects in to a host, and
   no GitHub setting, workflow or release edit can produce a valid signature.

The full flow (updater, host setup, key handling, rollback) is in
[impl/go/deploy/PULL-DEPLOY.md](impl/go/deploy/PULL-DEPLOY.md), and the reasoning in "Contributing
and deploys" in [docs/REWRITE-PLAN.md](docs/REWRITE-PLAN.md). The signing scripts and the pinned key
are owned by the maintainer in [CODEOWNERS](.github/CODEOWNERS); a PR that touches them gets extra
scrutiny.

Other implementations never deploy from this repo: no release, deploy or publish steps in their
workflows. Running your own copy on your own test server is fine and encouraged.
