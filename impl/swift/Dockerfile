FROM swift:6.4.2-noble AS build
WORKDIR /build
COPY Package.swift Package.resolved ./
COPY Sources/ Sources/
COPY Tests/ Tests/
COPY Tools/DatabaseMigration/ Tools/DatabaseMigration/

# Reuse dependency checkouts and compiled modules on the selected builder.
ARG SWIFT_JOBS=2
RUN --mount=type=cache,id=ciabot-swift-build,target=/build/.build,sharing=locked \
    swift build -c release --force-resolved-versions --jobs "$SWIFT_JOBS" && \
    install -D .build/release/ciabot /release/ciabot && \
    install -D .build/release/ciabot-migrate /release/ciabot-migrate && \
    find -L .build/release -maxdepth 1 -name '*.resources' -exec cp -R {} /release/ \;

FROM swift:6.4.2-noble-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates iproute2 sqlite3 yt-dlp && \
    rm -rf /var/lib/apt/lists/* && \
    useradd --system --uid 10001 --user-group --home-dir /data --create-home ciabot
COPY --from=build /release/ /opt/ciabot/
WORKDIR /data
USER ciabot
ENV CIABOT_DB=/data/ciabot.db
HEALTHCHECK --start-period=100s --interval=10s --timeout=5s --retries=3 \
    CMD test -f /tmp/ciabot-gateway-ready && \
        test "$(cat /tmp/ciabot-gateway-ready)" -gt "$(date +%s)" && \
        exec /opt/ciabot/ciabot --check-database
ENTRYPOINT ["/opt/ciabot/ciabot", "--gateway-healthcheck"]
