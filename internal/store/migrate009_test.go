package store

// Tests for migration 009 (issue #58): the tables score_calls and
// score_prompts. All data here is made up.

import (
	"database/sql"
	"testing"
)

// 009 on a database that already holds a scored job (like the VM): the old
// rows keep their values, and the new tables take a row that points at
// them. A row that names only the required columns gets the defaults.
func TestMigrate009_ScoreCallsOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/009")
	addScoredJob(t, db)
	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version, created_at)
		VALUES (1, 1, 7.8, '{}', 'old reasoning', 'old-model', 'score-v1-00000000', '2026-11-05T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO unscored_calls (job_id, called_at) VALUES (1, '2026-11-04T00:00:00Z')`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (009): %v", err)
	}

	t.Run("the old rows keep their values", func(t *testing.T) {
		var reasoning, calledAt string
		if err := db.QueryRow(`SELECT reasoning FROM scores WHERE id = 1`).Scan(&reasoning); err != nil || reasoning != "old reasoning" {
			t.Errorf("scores row: reasoning %q, err %v; want %q", reasoning, err, "old reasoning")
		}
		if err := db.QueryRow(`SELECT called_at FROM unscored_calls WHERE job_id = 1`).Scan(&calledAt); err != nil || calledAt != "2026-11-04T00:00:00Z" {
			t.Errorf("unscored_calls row: called_at %q, err %v", calledAt, err)
		}
	})

	t.Run("a full score_calls row and its prompt", func(t *testing.T) {
		mustExec(t, db, `INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at)
			VALUES ('score-v1-00000000', 'made-up prompt', '2026-11-05T00:00:00Z')`)
		mustExec(t, db, `INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort,
			                         max_tokens, answer_text, stop_reason, refusal_category, model, message_id, request_id,
			                         input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, duration_ms,
			                         error, quotes_removed, scores_id, is_debug)
			VALUES (1, '2026-11-05T00:00:00Z', 'score-v1-00000000', 'Company: Acme', 'claude-sonnet-5-5', 'low',
			        16000, '{}', 'end_turn', NULL, 'claude-sonnet-5-5', 'msg_made_up', 'req_made_up',
			        700, 0, 1100, 500, 4200, NULL, 1, 1, 0)`)
		var systemPrompt string
		var scoresID int64
		err := db.QueryRow(`
			SELECT p.system_prompt, c.scores_id
			FROM score_calls c
			JOIN score_prompts p ON p.prompt_version = c.prompt_version
			WHERE c.job_id = 1`).Scan(&systemPrompt, &scoresID)
		if err != nil || systemPrompt != "made-up prompt" || scoresID != 1 {
			t.Errorf("call joined to its prompt: %q, scores_id %d, err %v", systemPrompt, scoresID, err)
		}
	})

	t.Run("a failed call: NULL answer, the defaults", func(t *testing.T) {
		mustExec(t, db, `INSERT INTO score_calls (id, job_id, called_at, prompt_version, user_message, requested_model,
			                         effort, max_tokens, duration_ms, error)
			VALUES (2, 1, '2026-11-06T00:00:00Z', 'score-v1-00000000', 'Company: Acme', 'claude-sonnet-5-5',
			        'low', 16000, 120000, 'score call: context deadline exceeded')`)
		var answer sql.NullString
		var tokens, quotesRemoved, isDebug int
		err := db.QueryRow(`
			SELECT answer_text, input_tokens + cache_write_tokens + cache_read_tokens + output_tokens, quotes_removed, is_debug
			FROM score_calls
			WHERE id = 2`).Scan(&answer, &tokens, &quotesRemoved, &isDebug)
		if err != nil || answer.Valid || tokens != 0 || quotesRemoved != 0 || isDebug != 0 {
			t.Errorf("failed call: answer %v, tokens %d, quotes_removed %d, is_debug %d, err %v; want NULL and zeros",
				answer, tokens, quotesRemoved, isDebug, err)
		}
	})

	t.Run("is_debug is 0 or 1", func(t *testing.T) {
		_, err := db.Exec(`INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model,
			                         effort, max_tokens, duration_ms, is_debug)
			VALUES (1, '2026-11-06T00:00:00Z', 'v', 'm', 'model', 'low', 1, 1, 2)`)
		if err == nil {
			t.Error("is_debug = 2 was stored, want the CHECK to refuse it")
		}
	})

	t.Run("a call for a job that does not exist is refused", func(t *testing.T) {
		_, err := db.Exec(`INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model,
			                         effort, max_tokens, duration_ms)
			VALUES (99, '2026-11-06T00:00:00Z', 'v', 'm', 'model', 'low', 1, 1)`)
		if err == nil {
			t.Error("a score_calls row for job 99 was stored, want the foreign key to refuse it")
		}
	})
}

// A prompt version is stored once: a second row with the same version is
// refused, so the stage's INSERT ... ON CONFLICT DO NOTHING keeps the first.
func TestMigrate009_PromptVersionIsStoredOnce(t *testing.T) {
	db := openTestDB(t)
	mustExec(t, db, `INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at)
		VALUES ('score-v1-00000000', 'first text', '2026-11-05T00:00:00Z')`)

	if _, err := db.Exec(`INSERT INTO score_prompts (prompt_version, system_prompt, first_used_at)
		VALUES ('score-v1-00000000', 'other text', '2026-11-06T00:00:00Z')`); err == nil {
		t.Error("a second row with the same prompt_version was stored, want it refused")
	}
}
