-- Per-server settings as one JSON document (see settings.go).
CREATE TABLE guild_settings (
    guild_id   INTEGER PRIMARY KEY,
    settings   TEXT    NOT NULL,
    updated_at INTEGER NOT NULL -- unix seconds
);

-- A tally is a named counter with its own words, reaction and leaderboard.
CREATE TABLE tallies (
    guild_id   INTEGER NOT NULL,
    name       TEXT    NOT NULL,
    words      TEXT    NOT NULL, -- JSON array of {"text","mode"}
    reaction   TEXT    NOT NULL,
    header     TEXT    NOT NULL DEFAULT '',
    cooldown_s INTEGER NOT NULL DEFAULT 0,
    skip_urls  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (guild_id, name)
);

CREATE TABLE tally_counts (
    guild_id INTEGER NOT NULL,
    tally    TEXT    NOT NULL,
    user_id  INTEGER NOT NULL,
    count    INTEGER NOT NULL DEFAULT 0,
    last_at  INTEGER NOT NULL, -- unix seconds of the last counted message
    PRIMARY KEY (guild_id, tally, user_id),
    FOREIGN KEY (guild_id, tally) REFERENCES tallies (guild_id, name) ON DELETE CASCADE
);

CREATE INDEX tally_counts_leaderboard ON tally_counts (guild_id, tally, count DESC);

-- One bot-owned webhook per channel, reused for replays.
CREATE TABLE webhooks (
    channel_id INTEGER PRIMARY KEY,
    webhook_id INTEGER NOT NULL,
    token      TEXT    NOT NULL
);
