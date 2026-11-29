-- 004_detail_stage.sql: the detail stage (issue #9).
--
-- New state 'kept': the job passed the pre-filter, its description may
-- still be missing. The detail stage moves it to 'detailed' ("has all the
-- data needed for scoring"):
--
--   new -> kept -> detailed -> scored
--   new -> filtered_out
--
-- SQLite cannot change a CHECK constraint, so the table is rebuilt, as in
-- 003: create the new one, copy the rows, drop the old one, rename. Migrate
-- runs this file in one transaction, so a failure changes nothing.

CREATE TABLE applications_new (
    job_id           INTEGER PRIMARY KEY REFERENCES jobs(id),
    state            TEXT NOT NULL CHECK (state IN
                       ('new', 'kept', 'detailed', 'filtered_out', 'scored', 'notified',
                        'approved', 'applying', 'submitted', 'failed', 'skipped')),
    state_changed_at TEXT NOT NULL,
    error            TEXT,                      -- last error, NULL after a success
    reason           TEXT,                      -- why filtered_out, e.g. 'location: US only'
    attempts         INTEGER NOT NULL DEFAULT 0 -- failed tries since the last success or change
);

INSERT INTO applications_new (job_id, state, state_changed_at, error, reason, attempts)
    SELECT job_id, state, state_changed_at, error, reason, attempts FROM applications;

DROP TABLE applications;
ALTER TABLE applications_new RENAME TO applications;

CREATE INDEX idx_applications_state ON applications(state);

-- When the detail stage last fetched this job's description (UTC RFC 3339).
-- NULL = never fetched. Older than content_changed_at = fetch again.
-- Rows that are 'detailed' today come from sources whose list already has
-- the description, so they need no value here.
ALTER TABLE jobs ADD COLUMN detail_fetched_at TEXT;
