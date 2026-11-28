-- 003_match_states.sql: Phase 2 matching (issue #1).
--
-- applications becomes the work queue: a job in state 'new' waits to be
-- matched. New states 'detailed' (has all data needed for scoring) and
-- 'filtered_out' (dropped by a filter, see reason). attempts counts failed
-- tries since the last success or content change.
--
-- SQLite cannot change a CHECK constraint, so the table is rebuilt: create
-- the new one, copy the rows, drop the old one, rename. Migrate runs this
-- file in one transaction, so a failure changes nothing.

CREATE TABLE applications_new (
    job_id           INTEGER PRIMARY KEY REFERENCES jobs(id),
    state            TEXT NOT NULL CHECK (state IN
                       ('new', 'detailed', 'filtered_out', 'scored', 'notified',
                        'approved', 'applying', 'submitted', 'failed', 'skipped')),
    state_changed_at TEXT NOT NULL,
    error            TEXT,                      -- last error, NULL after a success
    reason           TEXT,                      -- why filtered_out, e.g. 'location: US only'
    attempts         INTEGER NOT NULL DEFAULT 0 -- failed tries since the last success or change
);

INSERT INTO applications_new (job_id, state, state_changed_at, error)
    SELECT job_id, state, state_changed_at, error FROM applications;

DROP TABLE applications;
ALTER TABLE applications_new RENAME TO applications;

CREATE INDEX idx_applications_state ON applications(state);

-- When the job's content (content_hash) last changed; equals first_seen_at
-- for a job that never changed. The poller compares it with the run's now.
ALTER TABLE jobs ADD COLUMN content_changed_at TEXT;
UPDATE jobs SET content_changed_at = first_seen_at;

-- Job fields the fetchers already return but were not stored yet.
ALTER TABLE jobs ADD COLUMN departments TEXT;     -- JSON array, e.g. '["Engineering"]'
ALTER TABLE jobs ADD COLUMN offices TEXT;         -- JSON array, e.g. '["Munich, Germany"]'
ALTER TABLE jobs ADD COLUMN posted_at TEXT;       -- as the ATS sends it
ALTER TABLE jobs ADD COLUMN employment_type TEXT; -- e.g. 'Full-time', 'Contract'; NULL = unknown

-- Jobs that are listed today were never matched: queue them once.
INSERT INTO applications (job_id, state, state_changed_at)
    SELECT id, 'new', strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
    FROM jobs
    WHERE delisted_at IS NULL
      AND id NOT IN (SELECT job_id FROM applications);
