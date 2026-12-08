FROM python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    CIABOT_SETTINGS_PATH=/data/settings.json

WORKDIR /app

COPY requirements.txt .
RUN pip install -r requirements.txt

# Run as an unprivileged user that owns the settings folder.
RUN useradd --system --uid 10001 --home-dir /app ciabot \
    && mkdir /data \
    && chown ciabot:ciabot /data

COPY ciabot ./ciabot

USER ciabot
VOLUME /data

CMD ["python", "-m", "ciabot"]
