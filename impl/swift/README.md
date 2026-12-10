# CIABot Swift rewrite

This starter package connects to the Discord Gateway with DiscordBM and runs the shared URL fixture. The remaining bot behavior and fixtures are tracked in [#112](https://github.com/nullposters/ciabot/issues/112) and defined in the [spec](../../spec/SPEC.md).

The [Swift implementation plan](.codex/implementation-plan.md) lists the stages, their prerequisites and the checks for each substage.

Use Swift 6.4.2 to match Linux CI. From this directory, run `swift test --force-resolved-versions` to build the package and run the token-free tests.

To try the Gateway connection, enable Message Content Intent on your Discord test application. Create `impl/swift/.env` with the following line, replacing the placeholder with your bot token.

```dotenv
DISCORD_TOKEN=your-bot-token
```

Run `swift run ciabot` from `impl/swift`. The bot reads `.env` from its working directory. An exported `DISCORD_TOKEN` takes precedence.
