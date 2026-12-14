-- Sync with other bots in a shared server (spec section 13).

-- A tally's topic (spec section 5.1) is kept so settings files carry it between bots. This bot
-- doesn't count by topic.
ALTER TABLE tallies ADD COLUMN topic TEXT NOT NULL DEFAULT '[]'; -- JSON array of strings
ALTER TABLE tallies ADD COLUMN topic_threshold INTEGER NOT NULL DEFAULT 35;

-- Messages already handled: kind 'count' with the tally in scope for a counted message, and kind
-- 'sync' with an empty scope for an applied sync message. Rows are deleted after about 15 days.
CREATE TABLE sync_seen (
    guild_id   INTEGER NOT NULL,
    kind       TEXT    NOT NULL,
    scope      TEXT    NOT NULL,
    message_id INTEGER NOT NULL,
    PRIMARY KEY (guild_id, kind, scope, message_id)
) WITHOUT ROWID;

CREATE INDEX sync_seen_message ON sync_seen (message_id);

-- The version of the newest event applied for each thing an event sets: 'settings', 'pause',
-- 'counts:<tally>', and '*' for a state event, which is newer than everything before it.
CREATE TABLE sync_versions (
    guild_id   INTEGER NOT NULL,
    thing      TEXT    NOT NULL,
    message_id INTEGER NOT NULL,
    position   INTEGER NOT NULL,
    PRIMARY KEY (guild_id, thing)
) WITHOUT ROWID;

-- The newest sync message applied, to catch up from after a restart.
CREATE TABLE sync_cursor (
    guild_id   INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL
);
