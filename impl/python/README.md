# CIABot: Python implementation

A community rewrite of CIABot in Python. Same joke, same behavior: it implements
[spec/SPEC.md](../../spec/SPEC.md), and it's complete when it passes every case in
[spec/cases/](../../spec/cases/).

It's for fun and for learning. It doesn't run as the production bot (that's [impl/go](../go/)) and
never deploys from this repo.

> **Status:** looking for a maintainer. Nothing here yet.

## Claiming it

1. Open an issue saying you'd like to maintain the Python implementation.
2. The maintainer adds you to [CODEOWNERS](../../.github/CODEOWNERS) for `/impl/python/`, so you
   review the PRs that touch this folder.
3. Set up CI and start building. [CONTRIBUTING.md](../../CONTRIBUTING.md) has the steps, including
   testing with your own Discord application.
