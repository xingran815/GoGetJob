-- 011_last_error.sql: keep the last fetch error of every board (issue #25).
--
-- last_error: why the last fetch of this company's board failed, at most
-- 500 characters, without the ATS and slug in front, for example
-- 'status 404: board not found'. A 429 is stored too. NULL = the last
-- fetch was fine, or none ran since the company was added or activated.
--
-- After this migration it stays NULL until the next poll reads the board.

ALTER TABLE companies ADD COLUMN last_error TEXT;
