-- 002_is_listed.sql: remember whether a job is shown on the public board.
-- 0 means the company hid it (still open, reachable by link); this is not
-- delisting (delisted_at = gone from the API). Existing rows were all
-- listed, because unlisted jobs were skipped before this migration.

ALTER TABLE jobs ADD COLUMN is_listed INTEGER NOT NULL DEFAULT 1;
