# Repository settings

The GitHub settings that back the review and deploy rules in [CONTRIBUTING.md](../CONTRIBUTING.md).
**The maintainer applies these by hand.** No workflow, bot or agent changes repository settings.

These settings are defense in depth. What actually reaches a running bot is decided by the
maintainer's release signature (see [impl/go/deploy/PULL-DEPLOY.md](../impl/go/deploy/PULL-DEPLOY.md)),
which no GitHub setting can grant or override. The settings make sure that what gets signed was
reviewed.

The commands below use `gh` (signed in as a repo admin) from a POSIX shell (Linux, macOS, WSL or
Git Bash). They need no `jq`: `gh api --jq` does the JSON edits.

```sh
R=repos/nullposters/ciabot
```

## Summary: what to change

As of this writing (compare with "Check the result" at the end):

| Setting | Now | Target |
|---|---|---|
| `main` ruleset: PR required, 1 approval | yes | yes |
| `main` ruleset: dismiss stale approvals on push | no | **yes** |
| `main` ruleset: require approval of the most recent push | no | **yes** |
| `main` ruleset: require CODEOWNERS review | no (only in classic branch protection) | **yes** |
| `main` ruleset: block force-push and deletion | yes | yes |
| `main` ruleset: bypass list | org admins and the repo admin role, always | **same actors, pull requests only** |
| `main` ruleset: required status checks | none | none for now (see below) |
| Classic branch protection on `main` | on, overlapping the ruleset | **delete**, after the ruleset update |
| Actions: default `GITHUB_TOKEN` | read-only, can't approve PRs | same |
| Actions: allowed actions | all | **GitHub-owned and this org's only, pinned to a full commit SHA** |
| Actions: approval for workflows from forks | first-time contributors | same (or stricter, see below) |
| Actions secrets | deploy-era secrets still stored | **remove the ones with no consumer** |

## 1. `main` ruleset

Target rules for `refs/heads/main`:

- Pull request required, 1 approval.
- Dismiss stale approvals when new commits are pushed.
- Require approval of the most recent push, so the last pusher can't approve their own commits.
- Require review from code owners ([.github/CODEOWNERS](../.github/CODEOWNERS)).
- Block force pushes (`non_fast_forward`) and deletion.
- Bypass only through a pull request. Today org admins and the repo admin role can bypass the
  ruleset "always", which includes pushing straight to `main`. Switch both to "pull requests only":
  a bypass then means merging a PR past its missing approval, an explicit choice on the PR page that
  stays on the record, and nobody can push to `main` directly.

Why keep a bypass at all: the maintainer is the only code owner of `/impl/go/`, `/spec/`,
`/.github/` and everything else not claimed by a community folder, and GitHub doesn't let anyone
approve their own PR. With code-owner review required and no bypass, the maintainer could never
merge their own PRs. If a second trusted person is added as a code owner of those paths, the bypass
list can be emptied instead (`bypass_actors: []` below). Either way, admins can edit the ruleset
itself, so this is about a clean default and a visible trail, not about stopping an admin; the
deploy signature is what stops a bad release.

A ruleset named `main` already exists with the PR, force-push and deletion rules. This updates it in
place, changing only the fields above and keeping everything else as it is (try it on a quiet
day; if the PUT is rejected with a 422 naming a field, drop that field from the body, e.g. add
`| del(.rules[].parameters.<field>?)`, or make the change in the web UI instead):

```sh
id=$(gh api $R/rulesets --jq '.[] | select(.name == "main") | .id')

gh api $R/rulesets/$id --jq '{
  name, target, enforcement, conditions,
  bypass_actors: [.bypass_actors[] | .bypass_mode = "pull_request"],
  rules: [.rules[] | if .type == "pull_request" then .parameters += {
    required_approving_review_count: 1,
    dismiss_stale_reviews_on_push: true,
    require_last_push_approval: true,
    require_code_owner_review: true
  } else . end]
}' | gh api -X PUT $R/rulesets/$id --input -
```

Then read it back: `rules` should have `deletion`, `non_fast_forward` and `pull_request` (they're
there today) with the new parameters, and each bypass actor `"bypass_mode": "pull_request"`:

```sh
gh api $R/rulesets/$id --jq '{bypass_actors, rules}'
```

In the web UI it's **Settings > Rules > Rulesets > main**: under **Bypass list** set each entry to
"For pull requests only";
under **Require a pull request before merging** tick **Dismiss stale pull request approvals when
new commits are pushed**, **Require review from Code Owners** and **Require approval of the most
recent reviewable push**.

### Classic branch protection

`main` also has classic branch protection (Settings > Branches) from before the ruleset. The two
stack, so it does no harm, but it means there are two places to read and edit the rules, and it
isn't enforced for admins anyway. Once the ruleset above is in place, delete
it:

```sh
gh api -X DELETE $R/branches/main/protection
```

## 2. Required status checks: not yet

The obvious setting, "require the Go CI check to pass", would block PRs. The CI workflows are
**path-filtered**: [ci.yml](../.github/workflows/ci.yml) only runs for PRs that touch `impl/go/`,
`spec/` or the workflow itself, and every other implementation's workflow is filtered to its own
folder the same way. When a
workflow is skipped by its `paths` filter, GitHub never creates its check, and a required check that
never reports stays "Expected — waiting for status" forever. So a docs-only PR, or one that only
touches `impl/python/`, could never merge.

Two ways to deal with it:

- **Don't require checks (recommended for now).** The required approval already covers it:
  reviewers don't approve a PR with red CI (see "Reviews" in CONTRIBUTING.md), and the release
  workflow runs the same checks again before it builds anything, so a broken `main` produces no
  release to sign.
- **Add an always-running aggregate job, then require only that.** A workflow with no `paths`
  filter that runs on every PR: a first job works out which areas changed (for example with
  `git diff --name-only` against the base branch, so no third-party action is needed), the area jobs
  run only when their area changed (skipping with a job-level `if:` is fine), and a final `gate` job
  with `if: always()` fails when any job it `needs` failed or was cancelled. Its check always
  reports, so it is safe to require. That's a workflow change for its own PR.

Once such a gate job exists, add it to the ruleset (put the job's `name:` as `context`; `15368` is
the GitHub Actions app, so only Actions can satisfy the check):

```sh
gh api $R/rulesets/$id --jq '{
  name, target, enforcement, conditions, bypass_actors,
  rules: (.rules + [{type: "required_status_checks", parameters: {
    strict_required_status_checks_policy: false,
    do_not_enforce_on_create: false,
    required_status_checks: [{context: "<gate job name>", integration_id: 15368}]
  }}])
}' | gh api -X PUT $R/rulesets/$id --input -
```

## 3. Actions

### Default token: read-only (already set)

Every workflow declares the permissions it needs; only the release job gets write access. The
default `GITHUB_TOKEN` stays read-only and can't approve pull requests. To set or re-check:

```sh
gh api -X PUT $R/actions/permissions/workflow \
  -f default_workflow_permissions=read -F can_approve_pull_request_reviews=false
```

UI: **Settings > Actions > General > Workflow permissions**.

### Allowed actions: GitHub-owned, SHA-pinned

Every workflow here uses only `actions/*` actions (checkout, setup-go, setup-python,
attest-build-provenance), all pinned to full commit SHAs and kept current by Dependabot. Allowing
nothing else, and requiring the pins, means a PR can't pull in a third-party action or a moving tag
without the maintainer changing this setting first. Workflows in this repo (like `release.yml`
calling `ci.yml`) are always allowed.

```sh
gh api -X PUT $R/actions/permissions \
  -F enabled=true -f allowed_actions=selected -F sha_pinning_required=true
gh api -X PUT $R/actions/permissions/selected-actions \
  -F github_owned_allowed=true -F verified_allowed=false
```

UI: **Settings > Actions > General > Actions permissions**: "Allow nullposters, and select
non-nullposters, actions and reusable workflows", tick "Allow actions created by GitHub", and tick
"Require actions to be pinned to a full-length commit SHA".

If a new implementation's workflow needs a third-party action, the maintainer adds it under
`patterns_allowed` (or "Allow specified actions") in the same PR review that adds the workflow. If
these calls fail with a 409, an organization policy sets them and an org owner has to change it
there.

### Approval for workflows from outside contributors (already set)

PRs from forks run workflows only after a maintainer approves them when the author is a first-time
contributor. With a read-only token and no secrets the risk is mostly wasted runner time, so that
is enough:

```sh
gh api -X PUT $R/actions/permissions/fork-pr-contributor-approval \
  -f approval_policy=first_time_contributors
```

`approval_policy=all_external_contributors` is the stricter choice (every fork PR from someone
outside the org waits for approval), at the cost of a click per PR.

UI: **Settings > Actions > General > Approval for running fork pull request workflows from
contributors**.

### Secrets: remove the deploy-era ones

The old deploy workflows are gone and no workflow on `main` reads a repository secret: CI and
releases need none, and deploys are signed and pulled instead. Remove the deploy-era secrets that
no longer have a consumer:

```sh
git grep -n 'secrets\.' -- .github     # should list nothing but comments
gh secret list -R nullposters/ciabot
gh secret delete <NAME> -R nullposters/ciabot       # for each one that's left over
```

Also check `gh secret list -R nullposters/ciabot --app dependabot`, `gh variable list -R
nullposters/ciabot` and **Settings > Environments** for leftovers. Rotate or revoke any credential
those secrets held at its source too: deleting it from GitHub doesn't invalidate it.

## Check the result

```sh
gh api $R/rulesets/$id --jq '{enforcement, bypass_actors, rules}'
gh api $R/branches/main/protection        # 404 "Branch not protected" after the delete
gh api $R/actions/permissions
gh api $R/actions/permissions/selected-actions
gh api $R/actions/permissions/workflow
gh api $R/actions/permissions/fork-pr-contributor-approval
gh secret list -R nullposters/ciabot
```

After changing the Actions settings, open a small PR (or re-run CI on an open one) to confirm the
workflows still start, and watch the next run of the Release workflow: it only runs after a merge
that touches `impl/go/` or `spec/`, so a PR doesn't exercise it. The SHA-pinning requirement also
applies to actions that other actions use internally; if the release fails on a pinning error,
turn `sha_pinning_required` back off and keep the GitHub-owned-only limit.
