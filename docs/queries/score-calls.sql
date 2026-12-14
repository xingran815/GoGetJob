-- score-calls.sql: what the scoring calls sent and got back (issue #58).
-- Read-only. Needs a migrated DB (009_score_calls.sql). Rows older than
-- score.keep_calls_days (default 30) are deleted by the scoring stage;
-- the system prompt texts in score_prompts stay.
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/score-calls.sql
--
-- Each query also works alone: copy it into `sqlite3 -readonly data/gogetjob.db`.
-- The first one needs a job id: change the 123 below.

.mode line

.print '== all calls of one job (job 123), oldest first =='
SELECT id, called_at, is_debug, requested_model, model, effort, stop_reason, refusal_category,
       error, quotes_removed, scores_id, message_id, request_id, duration_ms,
       input_tokens, cache_write_tokens, cache_read_tokens, output_tokens,
       prompt_version, user_message, answer_text
FROM score_calls
WHERE job_id = 123
ORDER BY called_at, id;

-- The system prompt one call read:
--   SELECT system_prompt FROM score_prompts WHERE prompt_version = '<prompt_version of the call>';

.mode column
.headers on

.print ''
.print '== failed calls of the last 7 days, newest first =='
SELECT id, job_id, called_at, is_debug, stop_reason, refusal_category, error, request_id
FROM score_calls
WHERE error IS NOT NULL
  AND called_at > strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-7 days')
ORDER BY called_at DESC, id DESC;

.print ''
.print '== tokens per day (UTC), debug runs included =='
-- input = not cached. The price per token differs for each column.
SELECT substr(called_at, 1, 10) AS day,
       COUNT(*)                 AS calls,
       SUM(error IS NOT NULL)   AS failed,
       SUM(input_tokens)        AS input,
       SUM(cache_write_tokens)  AS cache_write,
       SUM(cache_read_tokens)   AS cache_read,
       SUM(output_tokens)       AS output
FROM score_calls
GROUP BY day
ORDER BY day DESC;
