-- 017_stopped_at_jd_limit.sql: did the last vet of a board stop at the limit
-- of job descriptions (issue #102)? The question in Telegram says so.
--
--   stopped_at_jd_limit   1 = at least one job was not judged, because
--                         max_jds_per_board requests were sent already, failed
--                         ones included; 0 = no, or no vet yet
--
-- It cannot be worked out from jds_read: failed requests are not in it, and
-- the limit in config.yaml can change after the vet.
--
-- Existing rows get 0: the question about a board vetted before this migration
-- does not name the limit.

ALTER TABLE candidates ADD COLUMN stopped_at_jd_limit INTEGER NOT NULL DEFAULT 0
    CHECK (stopped_at_jd_limit IN (0, 1));
