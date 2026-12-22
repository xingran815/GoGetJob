-- 018_relevance_check.sql: the relevance check before the scoring (issue #69).
--
-- A cheap model reads the start of each 'detailed' job first. Only a clear
-- "no" drops the job (state 'filtered_out', reason 'check: ...').
--
--   applications.relevance_verdict
--     NULL       not checked yet: waits for the check, gets no scoring call
--     'maybe'    passed
--     'yes'      passed
--     'no'       dropped by the check
--     'failed'   3 checks failed: goes to the scorer unchecked
--   applications.relevance_attempts    failed checks so far
--
-- Both go back to NULL and 0 when the job's content changes (the poller's
-- upsert), so the job is checked again. With the check switched off the
-- scoring stage reads neither.
--
-- score_calls.is_relevance_check      1 = a call of the check, 0 = a scoring
--                                     call; its other columns mean the same
--
-- An older score_calls row is a scoring call. An older job counts as not
-- checked, but a job with a score counts as passed: a script that sends it
-- back to be scored again (docs/queries/redo-*.sql) must not have it dropped.

ALTER TABLE applications ADD COLUMN relevance_verdict TEXT
    CHECK (relevance_verdict IN ('no', 'maybe', 'yes', 'failed'));
ALTER TABLE applications ADD COLUMN relevance_attempts INTEGER NOT NULL DEFAULT 0;

UPDATE applications SET relevance_verdict = 'maybe'
WHERE job_id IN (SELECT job_id FROM scores);

ALTER TABLE score_calls ADD COLUMN is_relevance_check INTEGER NOT NULL DEFAULT 0
    CHECK (is_relevance_check IN (0, 1));
