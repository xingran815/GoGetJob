-- 006_score_result.sql: the scoring stage (issue #28).
--
-- One scores row = one answer of the scorer for one job. A job that is
-- scored again gets a new row; old rows stay as history, the newest counts.
--
-- New columns:
--
--   result_json    the scorer's whole answer, as JSON text. NULL only for a
--                  row written before this migration (there is none today:
--                  nothing has scored a job yet).
--   input_tokens   tokens the model read for this answer, as the scorer
--   cached_tokens  reports them; cached = read from the prompt cache, which
--   output_tokens  costs less; output = tokens the model wrote.
--                  (Token = the unit an LLM counts and bills text in.)
--                  0 for a row written before this migration.
--
-- The older columns, as the plan (docs/phase2-plan.html, section 8) fills
-- them: categories = the "categories" object of the answer (per category:
-- score, evidence, reason), which is more than the example in 001 shows;
-- reasoning = the answer's summary; salary_estimate = the salary text.
--
-- ALTER TABLE ... ADD COLUMN only: no table is rebuilt. 007 was merged
-- first, so on a database that already has 007 this file runs after it
-- (Migrate applies every file that is not recorded yet, in name order).
-- That is safe: this file touches only scores, 007 only applications.

ALTER TABLE scores ADD COLUMN result_json TEXT;
ALTER TABLE scores ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scores ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scores ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
