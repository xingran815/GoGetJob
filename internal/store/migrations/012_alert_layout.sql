-- 012_alert_layout.sql: what the new alert layout shows and records
-- (issue #71).
--
-- scores: two short texts for the alert, next to reasoning (the summary).
--
--   fits    what speaks for the job, e.g. 'MPI, C++, Linux clusters'
--   gap     what speaks against it, e.g. 'asks for 5+ years'
--
-- '' = the scorer had nothing to say. NULL = scored before this migration.
-- When both are empty or NULL, the alert shows the summary.
--
-- alert_sends: how the alert looked. A send can make two requests: when
-- Telegram refuses the buttons, the alert goes out once more with the
-- addresses as text. One row per alert all the same. is_silent, buttons and
-- the columns of 010 are those of the last request; duration_ms covers both.
--
--   is_silent         1 = sent without a sound, 0 = the phone rang
--   buttons           the buttons as Telegram got them (inline_keyboard, a
--                     list of rows), e.g.
--                     '[[{"text":"Open posting","url":"https://..."}]]';
--                     NULL = no buttons
--   buttons_refused   why Telegram refused the buttons, in its own words;
--                     NULL = it did not, or it said the same without them
--
-- The alerts sent before rang and had no buttons, as the defaults say.

ALTER TABLE scores ADD COLUMN fits TEXT;
ALTER TABLE scores ADD COLUMN gap  TEXT;

ALTER TABLE alert_sends ADD COLUMN is_silent       INTEGER NOT NULL DEFAULT 0 CHECK (is_silent IN (0, 1));
ALTER TABLE alert_sends ADD COLUMN buttons         TEXT;
ALTER TABLE alert_sends ADD COLUMN buttons_refused TEXT;
