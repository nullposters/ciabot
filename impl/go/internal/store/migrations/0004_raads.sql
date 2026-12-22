-- RAADS-R scores (spec section 12): one per person per server, with no history.
CREATE TABLE raads_scores (
    guild_id INTEGER NOT NULL,
    user_id  INTEGER NOT NULL,
    score    INTEGER NOT NULL CHECK (score BETWEEN 0 AND 240),
    PRIMARY KEY (guild_id, user_id)
) WITHOUT ROWID;
