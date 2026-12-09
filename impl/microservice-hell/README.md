# CIABot: microservice hell

A joke. CIABot, rebuilt as a "high-availability", "cloud-native", "enterprise-grade" distributed
system. One bot that deletes a word from a chat message, split across as many services as you can
justify (or can't): a trigger-word service, a dice-rolling service, a redaction-style service, a
message bus between them, a service mesh, a config service for the config service. Gloriously
over-engineered, and it still has to pass every case in [spec/cases/](../../spec/cases/) by
implementing [spec/SPEC.md](../../spec/SPEC.md). That's the bit: it behaves exactly like the small
Go binary, it just costs a lot more.

The target is a highly available Kubernetes deployment operated by the implementation owner, using
a separate Discord application. [impl/go](../go/) runs the production bot. Repository CI for a
community implementation is limited to checks under the [contribution rules](../../CONTRIBUTING.md).

**Status.** Planning is underway in [issue #78](https://github.com/nullposters/ciabot/issues/78).

- [Go feature inventory and proposed service boundaries](.codex/go-feature-inventory.md)
- [Agent workflow](AGENTS.md)
- [Reusable prompts](.codex/prompts/)
