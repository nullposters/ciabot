-- The spec's opt-in dossiers (spec section 10), for CIABOT_DOSSIERS=enlist. The dossier_* tables
-- are a different feature, roster dossiers: the two never share data.

-- A person who enlisted in a server, and so has a file there.
CREATE TABLE enlist_files (
    guild_id    INTEGER NOT NULL,
    user_id     INTEGER NOT NULL,
    enlisted_at INTEGER NOT NULL, -- unix seconds
    PRIMARY KEY (guild_id, user_id)
) WITHOUT ROWID;

-- A file's totals, one row a day. Which messages they count is remembered in sync_seen, with kind
-- 'record' and an empty scope.
CREATE TABLE enlist_days (
    guild_id INTEGER NOT NULL,
    user_id  INTEGER NOT NULL,
    day      INTEGER NOT NULL, -- days since the unix epoch, UTC
    totals   TEXT    NOT NULL, -- JSON, see EnlistTotals
    PRIMARY KEY (guild_id, user_id, day),
    FOREIGN KEY (guild_id, user_id) REFERENCES enlist_files (guild_id, user_id) ON DELETE CASCADE
) WITHOUT ROWID;

CREATE INDEX enlist_days_expiry ON enlist_days (day);
