-- 014_progress.sql: how far the owner is with a job (issue #72).
--
-- The second track of a job, next to applications.state:
--
--   state      what the tool did:   new, kept, detailed, scored, notified
--   progress   what comes after:    none, documents_ready, applied,
--                                   interviewing, offer, rejected, withdrawn
--
-- Only internal/store/progress.go writes these two tables. The poll writes
-- neither, so a changed posting, a new score or the delisting leaves them
-- as they are. No CHECK on the progress values: SQLite can change a CHECK
-- only by rebuilding the table, and later phases add values. The list in
-- progress.go refuses an unknown one.
--
-- job_progress: the value that counts now. No row = 'none'.
--
--   set_by   'owner' = set by hand, so the tool never changes it. A note
--            alone does not count as setting the value.
--
-- progress_changes: every change, written together with job_progress. Rows
-- are only added.
--
--   from_progress, to_progress   equal = the owner only added a note
--   note                         own words, e.g. 'call on Tuesday'; NULL = none
--
-- New tables only: nothing to copy, nothing an older row could break. The
-- old reserved states in applications.state (approved, applying, submitted,
-- failed, skipped) are used by no code and stay unused.

CREATE TABLE job_progress (
    job_id   INTEGER PRIMARY KEY REFERENCES jobs(id),
    progress TEXT NOT NULL,
    set_by   TEXT NOT NULL CHECK (set_by IN ('owner', 'tool'))
);

CREATE TABLE progress_changes (
    id            INTEGER PRIMARY KEY,
    job_id        INTEGER NOT NULL REFERENCES jobs(id),
    from_progress TEXT NOT NULL,
    to_progress   TEXT NOT NULL,
    changed_at    TEXT NOT NULL,                     -- UTC RFC 3339
    changed_by    TEXT NOT NULL CHECK (changed_by IN ('owner', 'tool')),
    note          TEXT
);

-- The history of one job, in the order it was saved.
CREATE INDEX progress_changes_job ON progress_changes (job_id, id);
