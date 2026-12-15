-- redo-broken-scores.sql: one time, after deploying issue #64.
-- Before #64 a broken answer was saved as a real score, and a saved score
-- is final. This sends those jobs back: state 'detailed', 0 attempts, so
-- the next polls score them again (one call each, about $0.01; at most
-- score.max_per_run per poll). Writes. The old scores rows stay as history.
--
-- Broken = the newest scores row of a job in state 'scored' breaks one of
-- the rules of checkNotBroken (internal/match/score_stage.go):
--   1. all four scores are 0, and location_verdict is not 'not_eligible'
--   2. the summary or a reason is shorter than 20 characters
--   3. location_verdict is 'eligible', and location_fit is 0
-- One difference: Go cuts junk like "}</br>" off the summary before it
-- counts the characters, this file does not. In the first 1,150 scores
-- that makes no difference.
--
--   sqlite3 data/gogetjob.db < docs/queries/redo-broken-scores.sql
--
-- Deploy first: the old binary could save a broken answer again. A second
-- run changes nothing.

.bail on
.timeout 5000

BEGIN IMMEDIATE; -- waits for a poll that is writing, instead of failing later

CREATE TEMP TABLE redo AS
WITH answers AS (
    SELECT s.job_id,
           s.result_json ->> '$.location_verdict'               AS verdict,
           s.result_json ->> '$.categories.tech_fit.score'      AS tech_fit,
           s.result_json ->> '$.categories.role_fit.score'      AS role_fit,
           s.result_json ->> '$.categories.seniority_fit.score' AS seniority_fit,
           s.result_json ->> '$.categories.location_fit.score'  AS location_fit,
           min(length(trim(s.result_json ->> '$.summary', char(9, 10, 13, 32))),
               length(trim(s.result_json ->> '$.categories.tech_fit.reason', char(9, 10, 13, 32))),
               length(trim(s.result_json ->> '$.categories.role_fit.reason', char(9, 10, 13, 32))),
               length(trim(s.result_json ->> '$.categories.seniority_fit.reason', char(9, 10, 13, 32))),
               length(trim(s.result_json ->> '$.categories.location_fit.reason', char(9, 10, 13, 32)))) AS shortest_text
    FROM scores s
    JOIN applications a ON a.job_id = s.job_id
    WHERE a.state = 'scored'
      AND s.id = (SELECT max(id) FROM scores WHERE job_id = s.job_id) -- the newest
)
SELECT job_id
FROM answers
WHERE (max(tech_fit, role_fit, seniority_fit, location_fit) = 0 AND verdict <> 'not_eligible')
   OR shortest_text < 20
   OR (verdict = 'eligible' AND location_fit = 0);

UPDATE applications
SET state = 'detailed', attempts = 0, error = NULL,
    state_changed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE job_id IN (SELECT job_id FROM redo)
  AND state = 'scored';

SELECT count(*) || ' jobs with a broken score back to detailed' FROM redo;

COMMIT;
