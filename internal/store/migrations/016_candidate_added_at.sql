-- 016_candidate_added_at.sql: when `gogetjob discover` added a board to the
-- company list (issue #101). The limit per day counts this column.
--
--   added_at   UTC RFC 3339; NULL = not added, or the board was in companies
--              already (added by hand): then company_id is set and the board
--              does not count for a day
--
-- decided_at cannot be counted: of a board the owner approved it is the time
-- of that decision, which may be days before the add.
--
-- Existing rows get NULL: before this migration nothing added a board.

ALTER TABLE candidates ADD COLUMN added_at TEXT;
