-- 008_unscored_calls.sql: the cap per day of the scoring stage counts every call.
--
-- One row = one scoring call that made no scores row: it failed, its answer
-- failed a check, or its job changed during the call. Rows are only added.
-- The scores rows and these rows are the calls score.max_per_day counts.
--
-- It was counted from applications.attempts before, which a success or a
-- content change sets back to 0: those calls dropped out of the count.
-- Nothing to copy from before this migration: no scorer has run yet.

CREATE TABLE unscored_calls (
    id        INTEGER PRIMARY KEY,
    job_id    INTEGER NOT NULL REFERENCES jobs(id),
    called_at TEXT NOT NULL                          -- UTC RFC 3339
);
