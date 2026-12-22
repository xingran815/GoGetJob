-- relevance-drops.sql: what the relevance check dropped (issue #69).
-- Read-only. Needs a migrated DB (018_relevance_check.sql).
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/relevance-drops.sql
--
-- A good job in the second list? Bring it back with its id (docs/deploy.md),
-- and tell the check about it in profile/relevance-profile.md.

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
.print '== the last 100 jobs the check dropped, newest first =='
SELECT a.job_id, a.state_changed_at, a.reason, c.name AS company, j.title, j.location
FROM applications a
JOIN jobs j      ON j.id = a.job_id
JOIN companies c ON c.id = j.company_id
WHERE a.relevance_verdict = 'no'
  AND a.state = 'filtered_out'
ORDER BY a.state_changed_at DESC, a.job_id DESC
LIMIT 100;
