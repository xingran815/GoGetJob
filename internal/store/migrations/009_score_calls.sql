-- 009_score_calls.sql: record every scoring call (issue #58).
--
-- score_calls: one row per call the scoring stage sent, failed ones
-- included, and one per debug run (`gogetjob score -job N`, is_debug = 1).
-- A job text over the length limit is never sent: no row. The scoring
-- stage deletes rows older than score.keep_calls_days at its start.
-- unscored_calls stays: it, not this table, feeds the cap per day.
--
--   job_id, called_at        which job, when (UTC RFC 3339, the run's clock:
--                            the start of the poll run, the same for all its
--                            calls; duration_ms says how long each took)
--   prompt_version           the system prompt in score_prompts
--   user_message             the exact text sent: company, title, ... job text
--   requested_model, effort, max_tokens   what the request asked for
--   answer_text              the answer text as it came; NULL = none came
--   stop_reason              e.g. end_turn, max_tokens, refusal; NULL = no answer
--   refusal_category         stop_details.category of a refusal; else NULL
--   model                    the model that answered (another one after a
--                            refusal fallback); NULL = no answer
--   message_id, request_id   to find the call in the Console or name it to support
--   input_tokens             the four numbers the price is made of, as the API
--   cache_write_tokens       counts them: input_tokens = NOT cached (unlike
--   cache_read_tokens        scores.input_tokens, which counts every input
--   output_tokens            token); 0 = no answer
--   duration_ms              how long the call took
--   error                    NULL = fine; else why the call or its checks failed
--   quotes_removed           quotes the checks removed (not in the job text)
--   scores_id                the scores row the call made; NULL = none
--   is_debug                 1 = made by `gogetjob score -job N`
--
-- score_prompts: prompt_version → the whole system prompt (score_v1.md and
-- the private profile), saved the first time a version is used. Rows of
-- both scores and score_prompts are never deleted.
--
-- New tables only: nothing to copy, nothing an older row could break.

CREATE TABLE score_prompts (
    prompt_version TEXT PRIMARY KEY,   -- e.g. score-v1-3fa2c9e1
    system_prompt  TEXT NOT NULL,      -- the whole text, as sent
    first_used_at  TEXT NOT NULL       -- UTC RFC 3339
);

CREATE TABLE score_calls (
    id                 INTEGER PRIMARY KEY,
    job_id             INTEGER NOT NULL REFERENCES jobs(id),
    called_at          TEXT NOT NULL,
    prompt_version     TEXT NOT NULL,
    user_message       TEXT NOT NULL,
    requested_model    TEXT NOT NULL,
    effort             TEXT NOT NULL,
    max_tokens         INTEGER NOT NULL,
    answer_text        TEXT,
    stop_reason        TEXT,
    refusal_category   TEXT,
    model              TEXT,
    message_id         TEXT,
    request_id         TEXT,
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    duration_ms        INTEGER NOT NULL,
    error              TEXT,
    quotes_removed     INTEGER NOT NULL DEFAULT 0,
    scores_id          INTEGER REFERENCES scores(id),
    is_debug           INTEGER NOT NULL DEFAULT 0 CHECK (is_debug IN (0, 1))
);

-- All calls of one job, in time order (docs/queries/score-calls.sql).
CREATE INDEX score_calls_job ON score_calls (job_id, called_at);
