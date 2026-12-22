-- relevance-drops.sql: what the relevance check dropped (issue #69).
-- predicted = the overall score (0 to 10) the check expects from the scorer.
-- Read-only. Needs a migrated DB (018_relevance_check.sql).
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/relevance-drops.sql
--
-- Good jobs in the second list? Lower score.relevance.min_score in
-- config.yaml, and bring them back by id (docs/deploy.md).

.mode column
.headers on

.print '== listed jobs per verdict (empty = not checked) =='
SELECT COALESCE(a.relevance_verdict, '') AS verdict,
       a.state,
       COALESCE(a.reason, '')            AS reason,
       COUNT(*)                          AS jobs
FROM applications a
JOIN jobs j ON j.id = a.job_id
WHERE j.delisted_at IS NULL
  AND (a.relevance_verdict IS NOT NULL OR a.state = 'detailed')
GROUP BY a.relevance_verdict, a.state, a.reason
ORDER BY jobs DESC;

.print ''
.print '== the 30 dropped jobs closest to the cut line, still listed =='
SELECT a.job_id, a.relevance_score AS predicted, a.reason, c.name AS company, j.title, j.location, j.url
FROM applications a
JOIN jobs j      ON j.id = a.job_id
JOIN companies c ON c.id = j.company_id
WHERE a.relevance_verdict = 'dropped'
  AND a.state = 'filtered_out'
  AND j.delisted_at IS NULL
ORDER BY a.relevance_score DESC, a.state_changed_at DESC, a.job_id DESC
LIMIT 30;

.print ''
.print '== the last 100 jobs the check dropped, newest first =='
SELECT a.job_id, a.state_changed_at, a.relevance_score AS predicted, a.reason, c.name AS company, j.title, j.location
FROM applications a
JOIN jobs j      ON j.id = a.job_id
JOIN companies c ON c.id = j.company_id
WHERE a.relevance_verdict = 'dropped'
  AND a.state = 'filtered_out'
ORDER BY a.state_changed_at DESC, a.job_id DESC
LIMIT 100;
