FROM swift:6.4.2-noble AS build
ARG TARGETARCH
WORKDIR /build
COPY Package.swift Package.resolved ./
COPY Sources/ Sources/
COPY Tests/ Tests/

# Reuse dependency checkouts and compiled modules on the selected builder.
RUN --mount=type=cache,id=ciabot-swift-build-${TARGETARCH},target=/build/.build,sharing=locked \
    swift build -c release --force-resolved-versions --static-swift-stdlib && \
    install -D .build/release/ciabot /release/ciabot && \
    strip --strip-debug /release/ciabot && \
    find -L .build/release -maxdepth 1 -name '*.resources' -exec cp -R {} /release/ \;

FROM ubuntu:noble AS topic-encoder
RUN apt-get update && \
    apt-get install -y --no-install-recommends build-essential cmake && \
    rm -rf /var/lib/apt/lists/*
WORKDIR /src/llama.cpp
# llama.cpp b13171, pinned to its release commit.
ADD --checksum=sha256:6d0d668d61d3fd223a78890ed6685cd412f3c118df8092ec5f45b9fea9c11759 \
    https://codeload.github.com/ggml-org/llama.cpp/tar.gz/88405c1afe4557e6e90e078650d94d61a3a568aa /tmp/llama.cpp.tar.gz
RUN tar -xzf /tmp/llama.cpp.tar.gz --strip-components=1 && \
    cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
        -DGGML_NATIVE=OFF -DGGML_OPENMP=OFF -DLLAMA_OPENSSL=OFF \
        -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_TOOLS=OFF -DLLAMA_BUILD_EXAMPLES=ON && \
    cmake --build build --target llama-embedding --parallel 4 && \
    install -Ds build/bin/llama-embedding /release/llama-embedding && \
    install -Dm 0644 LICENSE /release/licenses/llama.cpp-LICENSE && \
    install -Dm 0644 licenses/LICENSE-jsonhpp /release/licenses/LICENSE-jsonhpp
RUN install -m 0644 vendor/cpp-httplib/LICENSE /release/licenses/LICENSE-cpp-httplib && \
    install -m 0644 vendor/hash/xxhash/LICENSE /release/licenses/LICENSE-xxhash && \
    install -m 0644 vendor/hash/rotate-bits/LICENSE.md /release/licenses/LICENSE-rotate-bits && \
    install -m 0644 vendor/hash/sha256/LICENSE /release/licenses/LICENSE-sha256

FROM scratch AS topic-model
ADD --checksum=sha256:797b70c4edf85907fe0a49eb85811256f65fa0f7bf52166b147fd16be2be4662 \
    https://huggingface.co/second-state/All-MiniLM-L6-v2-Embedding-GGUF/resolve/0a7803f912e5d4c1490b46e4ad92e183ec9bfc91/all-MiniLM-L6-v2-ggml-model-f16.gguf \
    /all-MiniLM-L6-v2-ggml-model-f16.gguf

FROM ubuntu:noble
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates libcurl4t64 libstdc++6 sqlite3 tzdata yt-dlp zlib1g && \
    rm -rf /var/lib/apt/lists/* && \
    install -Dm 0644 /usr/share/common-licenses/Apache-2.0 /usr/share/doc/ciabot/MiniLM-LICENSE && \
    useradd --system --uid 10001 --user-group --home-dir /data --create-home ciabot
COPY --from=build /release/ /opt/ciabot/
COPY --from=topic-encoder /release/llama-embedding /opt/ciabot/bin/llama-embedding
COPY --from=topic-encoder /release/licenses/ /usr/share/doc/ciabot/
COPY --from=topic-model --chmod=0644 /all-MiniLM-L6-v2-ggml-model-f16.gguf \
    /opt/ciabot/all-MiniLM-L6-v2-ggml-model-f16.gguf
WORKDIR /data
USER ciabot
ENV STATE_DIRECTORY=/data \
    CIABOT_YTDLP=off \
    CIABOT_TOPIC_EXECUTABLE=/opt/ciabot/bin/llama-embedding \
    CIABOT_TOPIC_MODEL=/opt/ciabot/all-MiniLM-L6-v2-ggml-model-f16.gguf
HEALTHCHECK --start-period=100s --interval=10s --timeout=5s --retries=3 \
    CMD test -f /tmp/ciabot-gateway-ready && \
        test "$(cat /tmp/ciabot-gateway-ready)" -gt "$(date +%s)" && \
        exec /opt/ciabot/ciabot --check-database
ENTRYPOINT ["/opt/ciabot/ciabot", "--gateway-healthcheck"]
