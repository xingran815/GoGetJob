-- redo-workday-details.sql: one time, after deploying issue #22 part B.
-- Workday jobs detailed before #22 still hold the list's "2 Locations" and
-- have no exact posted_at and no employment_type. Their content hash never
-- changes, so the poller never sends them back. This does: state 'kept',
-- no detail_fetched_at, so the next polls fetch each detail again (at
-- most MaxPerRun per poll) and judge the new places and type. Writes.
-- Needs a migrated DB (004_detail_stage.sql); on an older one it stops at
-- the first error and changes nothing.
--
-- Backlog: the detail stage asks at most detail.max_per_run (default 500)
-- per poll, one request at a time. Its companies and ATSs take turns, so
-- new jobs of other boards do not wait behind this backlog. No new request
-- starts after detail.time_budget (default 10 min): one Workday company's
-- jobs take 2.6 s each, so a poll asks about 230 of them and the rest wait
-- for the next polls. A host with 5 failed requests in a row
-- (detail.host_failures_in_a_row) gets no more requests in that poll.
--
--   go run ./cmd/gogetjob migrate     # the VM: poll.sh migrates before every poll
--   sqlite3 data/gogetjob.db < docs/queries/redo-workday-details.sql

.bail on
.timeout 5000

BEGIN;

CREATE TEMP TABLE redo AS
SELECT j.id
FROM jobs j
JOIN companies c    ON c.id = j.company_id
JOIN applications a ON a.job_id = j.id
WHERE c.ats = 'workday'
  AND a.state = 'detailed'
  AND j.delisted_at IS NULL;

UPDATE jobs
SET detail_fetched_at = NULL
WHERE id IN (SELECT id FROM redo);

UPDATE applications
SET state = 'kept', reason = NULL, attempts = 0, error = NULL,
    state_changed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE job_id IN (SELECT id FROM redo);

SELECT count(*) || ' Workday jobs back to kept' FROM redo;

COMMIT;
