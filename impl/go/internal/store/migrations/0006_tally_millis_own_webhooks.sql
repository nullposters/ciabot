-- last_at is in Unix milliseconds from here on, so a cooldown counts fractions of a second.
UPDATE tally_counts SET last_at = last_at * 1000;

-- A cached webhook may be someone else's: only its name was checked. Forget them all, so each
-- channel's is looked up again, and only the bot's own is taken.
DELETE FROM webhooks;
