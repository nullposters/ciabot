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

## Changing behavior

The spec is the source of truth for what the bot does. A PR that changes behavior updates
[spec/SPEC.md](spec/SPEC.md) and the cases in [spec/cases/](spec/cases/) in the same PR, along with
the `impl/go` change. Other implementations catch up in their own PRs.

## Reviews

- Elide checks run on pull requests and pushes to `main` that touch the Elide project, the shared Python bot, the spec, or their Elide CI workflows. Run `mise run check` from `impl/elide` to reproduce them locally.
- PR triage labels changed paths using `.github/labeler.yml`. To enable AI suggestions for PRs and issues, configure the Actions secret `TYPESAFE_API_KEY`. The **Label triage** run summary shows suggestions from `.github/triage-policy.yml`. Set the repository variable `TRIAGE_LABEL_MODE` to `apply` to add those labels automatically.
- Every PR needs one human approval before it merges. Claude or other bot review comments are
  welcome, but they don't count as an approval.
- Code owners are requested automatically and review the folders they own (see
  [.github/CODEOWNERS](.github/CODEOWNERS)).
- CI must be green.

## Deploys

Only `impl/go` ships to the production bot, and only through the maintainer's signed release
process (see [docs/REWRITE-PLAN.md](docs/REWRITE-PLAN.md)). Other implementations never deploy from
this repo: no release, deploy or publish steps in their workflows. Running your own copy on your own
test server is fine and encouraged.
