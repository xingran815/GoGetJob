package store

// Tests for migration 010 (issue #59): the table alert_sends. All data
// here is made up.

import (
	"database/sql"
	"testing"
)

// 010 on a database that already holds a scored job with its score_calls
// row (like the VM): the old rows keep their values, and alert_sends takes
// a row that points at the job and its scores row.
func TestMigrate010_AlertSendsOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/010")
	addScoredJob(t, db)
	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version, created_at)
		VALUES (1, 1, 7.8, '{}', 'old reasoning', 'old-model', 'score-v1-00000000', '2026-11-05T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort,
		                         max_tokens, duration_ms, scores_id)
		VALUES (1, '2026-11-05T00:00:00Z', 'score-v1-00000000', 'Company: Acme', 'model', 'low', 1, 1, 1)`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (010): %v", err)
	}

	t.Run("the old rows keep their values", func(t *testing.T) {
		var reasoning string
		var scoresID int64
		if err := db.QueryRow(`SELECT reasoning FROM scores WHERE id = 1`).Scan(&reasoning); err != nil || reasoning != "old reasoning" {
			t.Errorf("scores row: reasoning %q, err %v; want %q", reasoning, err, "old reasoning")
		}
		if err := db.QueryRow(`SELECT scores_id FROM score_calls WHERE job_id = 1`).Scan(&scoresID); err != nil || scoresID != 1 {
			t.Errorf("score_calls row: scores_id %d, err %v; want 1", scoresID, err)
		}
	})

	t.Run("a send that worked", func(t *testing.T) {
		mustExec(t, db, `INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, http_status, telegram_message_id,
			                         error, is_systemic, duration_ms)
			VALUES (1, '2026-11-05T08:00:00Z', 1, '7.8 · Acme · Engineer', 200, 4711, NULL, 0, 180)`)
		var text string
		var messageID int64
		err := db.QueryRow(`
			SELECT a.message_text, a.telegram_message_id
			FROM alert_sends a
			JOIN scores s ON s.id = a.scores_id
			WHERE a.job_id = 1`).Scan(&text, &messageID)
		if err != nil || text != "7.8 · Acme · Engineer" || messageID != 4711 {
			t.Errorf("send joined to its scores row: %q, message id %d, err %v", text, messageID, err)
		}
	})

	t.Run("a send without an answer: NULL status and message id, is_systemic defaults to 0", func(t *testing.T) {
		mustExec(t, db, `INSERT INTO alert_sends (id, job_id, sent_at, scores_id, message_text, error, duration_ms)
			VALUES (2, 1, '2026-11-06T08:00:00Z', 1, 'text', 'telegram: job 1: send: timeout', 10000)`)
		var status, messageID sql.NullInt64
		var isSystemic int
		err := db.QueryRow(`SELECT http_status, telegram_message_id, is_systemic FROM alert_sends WHERE id = 2`).
			Scan(&status, &messageID, &isSystemic)
		if err != nil || status.Valid || messageID.Valid || isSystemic != 0 {
			t.Errorf("status %v, message id %v, is_systemic %d, err %v; want NULL, NULL, 0", status, messageID, isSystemic, err)
		}
	})

	t.Run("is_systemic is 0 or 1", func(t *testing.T) {
		_, err := db.Exec(`INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, is_systemic, duration_ms)
			VALUES (1, '2026-11-06T08:00:00Z', 1, 'text', 2, 1)`)
		if err == nil {
			t.Error("is_systemic = 2 was stored, want the CHECK to refuse it")
		}
	})

	t.Run("a send for a job or a scores row that does not exist is refused", func(t *testing.T) {
		if _, err := db.Exec(`INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, duration_ms)
			VALUES (99, '2026-11-06T08:00:00Z', 1, 'text', 1)`); err == nil {
			t.Error("an alert_sends row for job 99 was stored, want the foreign key to refuse it")
		}
		if _, err := db.Exec(`INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, duration_ms)
			VALUES (1, '2026-11-06T08:00:00Z', 99, 'text', 1)`); err == nil {
			t.Error("an alert_sends row for scores row 99 was stored, want the foreign key to refuse it")
		}
	})
}
