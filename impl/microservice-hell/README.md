# CIABot: microservice hell

A joke. CIABot, rebuilt as a "high-availability", "cloud-native", "enterprise-grade" distributed
system. One bot that deletes a word from a chat message, split across as many services as you can
justify (or can't): a trigger-word service, a dice-rolling service, a redaction-style service, a
message bus between them, a service mesh, a config service for the config service. Gloriously
over-engineered, and it still has to pass every case in [spec/cases/](../../spec/cases/) by
implementing [spec/SPEC.md](../../spec/SPEC.md). That's the bit: it behaves exactly like the small
Go binary, it just costs a lot more.

It doesn't run as the production bot (that's [impl/go](../go/)) and never deploys from this repo.

> **Status:** looking for a maintainer. Nothing here yet.

## Claiming it

1. Open an issue saying you'd like to maintain microservice hell.
2. The maintainer adds you to [CODEOWNERS](../../.github/CODEOWNERS) for `/impl/microservice-hell/`,
   so you review the PRs that touch this folder.
3. Set up CI and start building. [CONTRIBUTING.md](../../CONTRIBUTING.md) has the steps, including
   testing with your own Discord application.
