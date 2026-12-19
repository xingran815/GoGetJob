-- alert-sends.sql: what the notify stage sent to Telegram (issue #59).
-- Read-only. Needs a migrated DB (012_alert_layout.sql). Rows are never
-- deleted.
--
--   sqlite3 -readonly data/gogetjob.db < docs/queries/alert-sends.sql
--
-- Each query also works alone: copy it into `sqlite3 -readonly data/gogetjob.db`.
-- The first one needs a job id: change the 123 below.

.mode line

.print '== all sends of one job (job 123), oldest first =='
SELECT id, sent_at, scores_id, http_status, telegram_message_id, error, is_systemic, duration_ms,
       is_silent, buttons, buttons_refused, message_text
FROM alert_sends
WHERE job_id = 123
ORDER BY sent_at, id;

-- The scores row one alert was built from:
--   SELECT * FROM scores WHERE id = <scores_id of the send>;

.mode column
.headers on

.print ''
.print '== failed sends of the last 7 days, newest first =='
-- is_systemic 1 = not this alert's fault (network, 429, bad token, a
-- cancelled run): no attempt was counted.
SELECT id, job_id, sent_at, http_status, is_systemic, error
FROM alert_sends
WHERE error IS NOT NULL
  AND sent_at > strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-7 days')
ORDER BY sent_at DESC, id DESC;

.print ''
.print '== jobs that got more than one alert =='
-- At least once: a crash between the send and the save sends it again.
-- A job whose content changed is scored and sent again too.
SELECT job_id,
       COUNT(*)     AS alerts,
       MIN(sent_at) AS first_sent,
       MAX(sent_at) AS last_sent
FROM alert_sends
WHERE error IS NULL
GROUP BY job_id
HAVING COUNT(*) > 1
ORDER BY alerts DESC, last_sent DESC;
