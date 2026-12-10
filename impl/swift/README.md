# CIABot Swift rewrite

This Swift package validates startup settings and connects to the Discord Gateway with DiscordBM. The offline tests cover Unicode term matching and URL detection using the shared fixtures. The remaining bot behavior and fixtures are tracked in [#112](https://github.com/nullposters/ciabot/issues/112) and defined in the [spec](../../spec/SPEC.md).

The [Swift implementation plan](.codex/implementation-plan.md) lists the stages, their prerequisites and the checks for each substage.

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to build the package and run the token-free tests.

To try the Gateway connection, enable Message Content Intent on your Discord test application and provide its bot token through the `DISCORD_TOKEN` environment variable. To keep the token in a private local file, create `impl/swift/.env` with this assignment and replace the placeholder with your test token.

```dotenv
DISCORD_TOKEN=your-bot-token
```

From `impl/swift`, have your shell export the assignment before it launches CIABot.

```sh
set -a
. ./.env
set +a
swift run ciabot
```

CIABot reads startup settings from the process environment. See [spec §2.1](../../spec/SPEC.md#21-environment-variables) for the optional settings and their defaults.
