-- feedback.sql: how many alerts were right (issue #73).
-- Read-only. Needs a migrated DB (013_feedback_taps.sql). Rows are never
-- deleted.
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/feedback.sql
--
-- Each query also works alone: copy it into `sqlite3 -readonly data/gogetjob.db`.
--
-- What counts: one line per job that got an alert, with its newest alert
-- (the score it was sent with) and its newest answer, from Telegram or from
-- the job page. Like, then dislike = a dislike.

.mode column
.headers on

.print '== all alerts =='
-- liked_percent: of the answered ones.
WITH answers AS (
  SELECT job_id, verdict, reason, MAX(id) FROM feedback GROUP BY job_id
), alerts AS (
  SELECT job_id, scores_id, MAX(id) FROM alert_sends WHERE error IS NULL GROUP BY job_id
)
SELECT COUNT(*)                                                      AS alerts,
       COUNT(answers.verdict)                                        AS answered,
       COUNT(*) FILTER (WHERE answers.verdict = 'like')              AS liked,
       CAST(ROUND(100 * AVG(answers.verdict = 'like')) AS INTEGER)   AS liked_percent
FROM alerts
LEFT JOIN answers ON answers.job_id = alerts.job_id;

.print ''
.print '== per score range: from score_from to 0.5 above it =='
-- Sets notify.min_overall and notify.top_overall. + 1e-9: a 6.0 can be
-- stored as 5.9999999999999991.
WITH answers AS (
  SELECT job_id, verdict, reason, MAX(id) FROM feedback GROUP BY job_id
), alerts AS (
  SELECT job_id, scores_id, MAX(id) FROM alert_sends WHERE error IS NULL GROUP BY job_id
)
SELECT PRINTF('%.1f', CAST((scores.overall + 1e-9) * 2 AS INTEGER) / 2.0) AS score_from,
       COUNT(*)                                                      AS alerts,
       COUNT(answers.verdict)                                        AS answered,
       COUNT(*) FILTER (WHERE answers.verdict = 'like')              AS liked,
       CAST(ROUND(100 * AVG(answers.verdict = 'like')) AS INTEGER)   AS liked_percent
FROM alerts
JOIN scores       ON scores.id = alerts.scores_id
LEFT JOIN answers ON answers.job_id = alerts.job_id
GROUP BY score_from
ORDER BY MIN(scores.overall) DESC;

.print ''
.print '== disliked alerts per reason =='
-- reasons: the four of store.DislikeReasons. The job page saves details
-- behind one, 'wrong place: only on site'. 'own words' = details alone.
WITH reasons(name) AS (
  VALUES ('wrong work'), ('wrong level'), ('wrong place'), ('other')
), answers AS (
  SELECT job_id, verdict, reason, MAX(id) FROM feedback GROUP BY job_id
)
SELECT CASE
         WHEN answers.reason IS NULL THEN 'no reason given'
         ELSE COALESCE(reasons.name, 'own words')
       END      AS why,
       COUNT(*) AS disliked
FROM answers
LEFT JOIN reasons ON answers.reason = reasons.name OR INSTR(answers.reason, reasons.name || ': ') = 1
WHERE verdict = 'dislike'
  AND job_id IN (SELECT job_id FROM alert_sends WHERE error IS NULL)
GROUP BY why
ORDER BY disliked DESC, why;

.print ''
.print '== disliked alerts with details =='
WITH reasons(name) AS (
  VALUES ('wrong work'), ('wrong level'), ('wrong place'), ('other')
), answers AS (
  SELECT job_id, verdict, reason, MAX(id) FROM feedback GROUP BY job_id
)
SELECT job_id,
       COALESCE(reasons.name, 'own words')                                AS why,
       COALESCE(SUBSTR(reason, LENGTH(reasons.name || ': ') + 1), reason) AS details
FROM answers
LEFT JOIN reasons ON answers.reason = reasons.name OR INSTR(answers.reason, reasons.name || ': ') = 1
WHERE verdict = 'dislike'
  AND reason <> COALESCE(reasons.name, '')
  AND job_id IN (SELECT job_id FROM alert_sends WHERE error IS NULL)
ORDER BY job_id;

.print ''
.print '== answers to jobs without an alert (job page only) =='
WITH answers AS (
  SELECT job_id, verdict, reason, MAX(id) FROM feedback GROUP BY job_id
)
SELECT COUNT(*) FILTER (WHERE verdict = 'like')    AS liked,
       COUNT(*) FILTER (WHERE verdict = 'dislike') AS disliked
FROM answers
WHERE job_id NOT IN (SELECT job_id FROM alert_sends WHERE error IS NULL);
