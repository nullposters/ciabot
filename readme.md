# CIABot

The glowiest bot in all of Discord. It watches for trigger words, and every so often "the government"
deletes your message and replays a censored copy under your own name and avatar. It also keeps
per-word reaction tallies with leaderboards. ~~It also props up based puppet dictators in South American countries.~~

## Layout

This repo holds more than one implementation of the same bot. They all live on `main`, each in its
own folder, and they all follow one behavior contract.

| Path | What |
|---|---|
| [`impl/go/`](impl/go/) | The mainline Go implementation. The only one that runs as the production bot. |
| [`impl/python/`](impl/python/) | A community Python rewrite, maintained by @isthistechsupport. |
| [`impl/microservice-hell/`](impl/microservice-hell/) | A "high-availability" microservice rewrite. A joke. Looking for a maintainer. |
| [`impl/swift/`](impl/swift) | A community Swift rewrite, maintained by @emilybelnavis
| [`spec/`](spec/) | The behavior contract ([SPEC.md](spec/SPEC.md)) and the shared test cases every implementation must pass ([cases/](spec/cases/)). |
| [`docs/`](docs/) | Design notes, including the [Go rewrite plan](docs/REWRITE-PLAN.md). |

Only `impl/go` runs as the production bot. The other implementations are for fun and never deploy
from this repo.

## Where to start

- Want to contribute, or start a rewrite in your favorite language? Read [CONTRIBUTING.md](CONTRIBUTING.md).
- Want to know exactly what the bot does? Read [spec/SPEC.md](spec/SPEC.md).
- Want to build or run the Go bot? Read [impl/go/README.md](impl/go/README.md).

The old .NET bot is preserved at the `dotnet-final` tag.

## ɴᴜʟʟposting

If you've somehow managed to stumble across this bot outside our little developer community, join us on
[Programmer ɴᴜʟʟposting](https://www.facebook.com/groups/programmer.nullposting), or on our
[Discord server](https://discord.gg/nullclub).

## License

Open source under the [MIT license](LICENSE).
