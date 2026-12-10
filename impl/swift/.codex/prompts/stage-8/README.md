# Stage 8 — Gateway delivery and conformance

Integrated stages 1–7. Use 7d’s recording DiscordClient for adapter checks. The 8b writer owns the replay outcome type. Return the original or delivered replay ID on confirmed outcomes, and both message IDs with a terminal cleanup failure if removing the replay also fails. The 8a writer supplies message and permission inputs. The 8c writer integrates the two implementations.

| Assignment | Plan ID | Requires |
| --- | --- | --- |
| [8.1 Route and filter gateway events](8.1.md) | 8a | Stage entry |
| [8.2 Deliver a replay and recover from failure](8.2.md) | 8b | Stage entry |
| [8.3 Compose all effects on each message](8.3.md) | 8c | 8a, 8b |
| [8.4 Audit conformance](8.4.md) | 8d | 8c |

Run `swift test --force-resolved-versions` from `impl/swift/` on the integrated stage revision. Follow the [dispatch instructions](../README.md) for ownership and handoff.
