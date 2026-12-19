-- redo-waiting-alerts.sql: one time, after deploying issue #63.
-- Before #63 a stated deal-breaker or a ruled-out level did not cap the
-- overall score. This sends the jobs that wait for an alert with such an
-- old score back: state 'detailed', 0 attempts, so the next polls score
-- them again before they are alerted (one call each, about $0.011; at most
-- score.max_per_run per poll and score.max_per_day). Writes. The old scores
-- rows stay as history, and jobs already alerted stay as they are.
--
-- Waiting = state 'scored', and the newest scores row
--   1. reaches the alert line: 6.0, the default of notify.min_overall.
--      Change it below when config.yaml sets another one.
--   2. is from before #63: prompt_version score-v1- or score-v2-
--
-- A delisted job is moved too; it is scored only if it is listed again.
--
--   flock data/poll.lock sqlite3 data/gogetjob.db < docs/queries/redo-waiting-alerts.sql
--
-- Deploy first: the old binary would score them without the new caps. The
-- lock is the one of poll.sh: it waits for a poll that still runs. A second
-- run changes nothing, because the new scores are score-v3- or later.

.bail on
.timeout 5000

BEGIN IMMEDIATE; -- waits for a poll that is writing, instead of failing later

CREATE TEMP TABLE redo AS
SELECT a.job_id
FROM applications a
JOIN scores s ON s.id = (SELECT max(id) FROM scores WHERE job_id = a.job_id) -- the newest
WHERE a.state = 'scored'
  AND s.overall >= 6.0 - 1e-9 -- the tolerance of the notify stage (overallTolerance)
  AND (s.prompt_version LIKE 'score-v1-%' OR s.prompt_version LIKE 'score-v2-%');

UPDATE applications
SET state = 'detailed', attempts = 0, error = NULL,
    state_changed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE job_id IN (SELECT job_id FROM redo)
  AND state = 'scored';

SELECT count(*) || ' jobs waiting for an alert back to detailed' FROM redo;

COMMIT;
