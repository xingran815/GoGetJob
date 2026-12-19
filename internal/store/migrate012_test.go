package store

// Tests for migration 012 (issue #71): fits and gap in scores; is_silent,
// buttons and buttons_refused in alert_sends. All data here is made up.

import (
	"database/sql"
	"testing"
)

// 012 on a database that already holds a score and its alert (like the
// VM): both rows keep their values. The old score has no fits and no gap,
// and the old alert rang and had no buttons.
func TestMigrate012_AlertLayoutOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/012")
	addScoredJob(t, db)
	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version, created_at)
		VALUES (1, 1, 7.8, '{}', 'old summary', 'old-model', 'score-v3-00000000', '2026-12-05T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO alert_sends (id, job_id, sent_at, scores_id, message_text, http_status, telegram_message_id, duration_ms)
		VALUES (1, 1, '2026-12-05T08:00:00Z', 1, '7.8 · Acme · Engineer', 200, 4711, 180)`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (012): %v", err)
	}

	t.Run("the old score keeps its summary and has no fits and no gap", func(t *testing.T) {
		var reasoning string
		var fits, gap sql.NullString
		err := db.QueryRow(`SELECT reasoning, fits, gap FROM scores WHERE id = 1`).Scan(&reasoning, &fits, &gap)
		if err != nil || reasoning != "old summary" || fits.Valid || gap.Valid {
			t.Errorf("reasoning %q, fits %v, gap %v, err %v; want the old summary, NULL, NULL", reasoning, fits, gap, err)
		}
	})

	t.Run("the old alert keeps its text, rang, and had no buttons", func(t *testing.T) {
		var text string
		var isSilent int
		var buttons, refused sql.NullString
		err := db.QueryRow(`SELECT message_text, is_silent, buttons, buttons_refused FROM alert_sends WHERE id = 1`).
			Scan(&text, &isSilent, &buttons, &refused)
		if err != nil || text != "7.8 · Acme · Engineer" || isSilent != 0 || buttons.Valid || refused.Valid {
			t.Errorf("text %q, is_silent %d, buttons %v, buttons_refused %v, err %v; want the old text, 0, NULL, NULL",
				text, isSilent, buttons, refused, err)
		}
	})

	t.Run("is_silent is 0 or 1", func(t *testing.T) {
		if _, err := db.Exec(`UPDATE alert_sends SET is_silent = 2 WHERE id = 1`); err == nil {
			t.Error("is_silent = 2 was stored, want the CHECK to refuse it")
		}
	})
}
