-- 013_feedback_taps.sql: save each tap on a Telegram button once (issue #73).
--
-- feedback (001) was empty until now. Rows are only added, never changed:
-- one per tap in Telegram and one per press on the job page. The newest row
-- of a job (the highest id) counts, so always look at that row, never at
-- COUNT(*).
--
--   reason                 'wrong work', 'wrong level', 'wrong place' or
--                          'other' from Telegram, own words from the job
--                          page. NULL = none given. In Telegram a dislike and
--                          its reason are two taps, so two rows: the second
--                          one holds both.
--   telegram_callback_id   Telegram's id of the tap (callback_query.id); NULL
--                          = the answer came from the job page. Telegram can
--                          deliver a tap again after a restart of `gogetjob
--                          serve`: the unique index lets it in only once.
--
-- alert_sends.buttons (012) now also holds the row of like and dislike, and a
-- send can make three requests: the last one, without any button, only when
-- Telegram refuses that row too.

ALTER TABLE feedback ADD COLUMN telegram_callback_id TEXT;

CREATE UNIQUE INDEX feedback_telegram_callback ON feedback (telegram_callback_id);
