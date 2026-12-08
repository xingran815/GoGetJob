-- 007_last_failed_at.sql: stuck detail jobs get new tries (issue #30).
--
-- When the last failed detail request of this job was (UTC RFC 3339).
-- NULL = never failed, or failed before this migration. Set together with
-- attempts + 1; cleared together with attempts and error after a success.
-- The detail stage gives a job with 3 failed attempts new tries 24 hours
-- after this time, or at once when it is NULL.
--
-- (006 is kept for the scores table of issue #28.) On a database that
-- already has 007, 006 runs after it: 006 must not rebuild applications,
-- or this column is lost.

ALTER TABLE applications ADD COLUMN last_failed_at TEXT;
