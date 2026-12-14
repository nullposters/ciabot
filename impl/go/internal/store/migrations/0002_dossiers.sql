CREATE TABLE dossier_guilds (
    guild_id TEXT PRIMARY KEY,
    active_since INTEGER NOT NULL DEFAULT 0,
    channels TEXT NOT NULL,
    share_channel TEXT NOT NULL,
    topics TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE dossier_members (
    guild_id TEXT NOT NULL REFERENCES dossier_guilds(guild_id) ON DELETE CASCADE,
    user_id TEXT NOT NULL,
    enrolled_at INTEGER NOT NULL,
    PRIMARY KEY (guild_id, user_id)
);

CREATE TABLE dossier_days (
    guild_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    day INTEGER NOT NULL,
    totals TEXT NOT NULL,
    PRIMARY KEY (guild_id, user_id, channel_id, day),
    FOREIGN KEY (guild_id, user_id) REFERENCES dossier_members(guild_id, user_id) ON DELETE CASCADE
);
CREATE INDEX dossier_days_expiry ON dossier_days(day);

CREATE TABLE dossier_receipts (
    guild_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    day INTEGER NOT NULL,
    scored INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (guild_id, message_id),
    FOREIGN KEY (guild_id, user_id) REFERENCES dossier_members(guild_id, user_id) ON DELETE CASCADE
);
CREATE INDEX dossier_receipts_expiry ON dossier_receipts(day);
CREATE INDEX dossier_receipts_member ON dossier_receipts(guild_id, user_id);
