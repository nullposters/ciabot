FROM python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    CIABOT_DB=/data/ciabot.db

WORKDIR /app

# ffmpeg lets a video upload (embed fixes) that's too big whole, or not H.264, go out as a smaller
# version joined without re-encoding, or failing that re-encoded to fit. Build with
# CIABOT_FFMPEG=false to leave it out: those videos get the link.
ARG CIABOT_FFMPEG=true
RUN if [ "$CIABOT_FFMPEG" = "true" ]; then \
        apt-get update \
        && apt-get install --yes --no-install-recommends ffmpeg \
        && rm -rf /var/lib/apt/lists/*; \
    fi

COPY requirements.txt requirements-topics.txt ./
RUN pip install -r requirements.txt

# Topics (experimental): keyword redaction and topic tallies. The model is downloaded here, while
# building, so the running bot never downloads anything. Build with CIABOT_TOPICS=false to leave
# it out: the image is about 300 MB smaller and the bot needs less memory (for a Raspberry Pi). The
# download writes some files readable by root only, and the bot runs as its own user: chmod.
ARG CIABOT_TOPICS=true
ARG CIABOT_TOPIC_MODEL=sentence-transformers/all-MiniLM-L6-v2
ENV CIABOT_MODEL_DIR=/app/models \
    CIABOT_TOPIC_MODEL=${CIABOT_TOPIC_MODEL}
RUN if [ "$CIABOT_TOPICS" = "true" ]; then \
        pip install -r requirements-topics.txt \
        && python -c "import os; from fastembed import TextEmbedding; \
TextEmbedding(os.environ['CIABOT_TOPIC_MODEL'], cache_dir=os.environ['CIABOT_MODEL_DIR'])" \
        && chmod -R a+rX "$CIABOT_MODEL_DIR"; \
    fi
ENV HF_HUB_OFFLINE=1

# Run as an unprivileged user that owns the data folder.
RUN useradd --system --uid 10001 --home-dir /app ciabot \
    && mkdir /data \
    && chown ciabot:ciabot /data

# With ciabot/build-info.txt, when deploy/build-info.sh wrote it: the commits the bot announces.
COPY ciabot ./ciabot

USER ciabot
VOLUME /data

# Healthy while the bot is connected to Discord: it touches this file every 20 seconds then. The
# updater (deploy/updater.py) waits for this before keeping a new install.
HEALTHCHECK --interval=30s --timeout=10s --start-period=2m --retries=3 \
    CMD ["sh", "-c", "test -n \"$(find /tmp/ciabot-alive -mmin -2 2>/dev/null)\""]

CMD ["python", "-m", "ciabot"]
