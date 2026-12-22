-- 018_relevance_check.sql: the relevance check before the scoring (issue #69).
--
-- A cheap model reads each 'detailed' job first and predicts the scores the
-- scorer would give; Go computes the overall from them. A job below the cut
-- line (score.relevance.min_score) is dropped (state 'filtered_out', reason
-- 'check: ...').
--
--   applications.relevance_verdict
--     NULL       not checked yet: waits for the check, gets no scoring call
--     'dropped'  predicted score below the cut line of that run
--     'kept'     goes to the scorer; also set when a job is scored without a
--                check, so that it is not checked when sent back to be scored
--     'unknown'  3 checks failed: goes to the scorer unchecked
--   applications.relevance_score       the predicted overall, 0 to 10; NULL =
--                                      not checked, or 'unknown'
--   applications.relevance_attempts    failed checks so far
--
-- All three go back to NULL, NULL and 0 when the job's content changes (the
-- poller's upsert), so the job is checked again. With the check switched off
-- the scoring stage ignores them.
--
-- score_calls.is_relevance_check      1 = a call of the check, 0 = a scoring
--                                     call; its other columns mean the same
--
-- An older score_calls row is a scoring call. An older job counts as not
-- checked, but a job with a score counts as kept, without a predicted
-- score: a script that sends it back to be scored again
-- (docs/queries/redo-*.sql) must not have it dropped.

ALTER TABLE applications ADD COLUMN relevance_verdict TEXT
    CHECK (relevance_verdict IN ('dropped', 'kept', 'unknown'));
ALTER TABLE applications ADD COLUMN relevance_score REAL;
ALTER TABLE applications ADD COLUMN relevance_attempts INTEGER NOT NULL DEFAULT 0;

UPDATE applications SET relevance_verdict = 'kept'
WHERE job_id IN (SELECT job_id FROM scores);

ALTER TABLE score_calls ADD COLUMN is_relevance_check INTEGER NOT NULL DEFAULT 0
    CHECK (is_relevance_check IN (0, 1));
