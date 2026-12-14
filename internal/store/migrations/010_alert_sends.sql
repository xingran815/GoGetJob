-- 010_alert_sends.sql: record every alert send (issue #59).
--
-- alert_sends: one row per send the notify stage started, failed ones
-- included. A run stopped before a send starts makes no row for it. No
-- clean-up: only good jobs get an alert, so the table stays small.
--
--   job_id, sent_at          which job, when (UTC RFC 3339, the run's clock:
--                            the start of the poll run, the same for all its
--                            sends; duration_ms says how long each took)
--   scores_id                the scores row the alert was built from (the
--                            job's newest at the time of the send)
--   message_text             the exact text sent to Telegram
--   http_status              status of Telegram's answer; NULL = none came
--   telegram_message_id      id of the message in the chat, from the answer;
--                            NULL = the send failed (or, with error NULL,
--                            the answer held no id)
--   error                    NULL = fine; else the error text
--   is_systemic              1 = not this alert's fault, so no attempt was
--                            counted: an error every job would hit (network,
--                            429, bad token), or the run was cancelled during
--                            the send
--   duration_ms              how long the send took
--
-- Never stored: the bot token and the chat id.
--
-- A new table only: nothing to copy, nothing an older row could break.

CREATE TABLE alert_sends (
    id                  INTEGER PRIMARY KEY,
    job_id              INTEGER NOT NULL REFERENCES jobs(id),
    sent_at             TEXT NOT NULL,
    scores_id           INTEGER NOT NULL REFERENCES scores(id),
    message_text        TEXT NOT NULL,
    http_status         INTEGER,
    telegram_message_id INTEGER,
    error               TEXT,
    is_systemic         INTEGER NOT NULL DEFAULT 0 CHECK (is_systemic IN (0, 1)),
    duration_ms         INTEGER NOT NULL
);

-- All sends of one job, in time order (docs/queries/alert-sends.sql).
CREATE INDEX alert_sends_job ON alert_sends (job_id, sent_at);
