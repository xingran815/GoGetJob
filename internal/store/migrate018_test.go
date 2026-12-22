package store

// Tests for migration 018 (issue #69): the columns of the relevance check.
// All data here is made up.

import (
	"database/sql"
	"testing"
)

// 018 on a database that already holds a scored job with its score_calls
// row (like the VM): the job counts as passed, its call as a scoring call,
// and the old values stay. A job without a score counts as not checked.
func TestMigrate018_RelevanceColumnsOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/018")
	addScoredJob(t, db)
	mustExec(t, db, `INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version)
		VALUES (1, 7, '{}', 'r', 'model', 'score-v1-00000000')`)
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, first_seen_at, last_seen_at, content_hash)
		SELECT 2, company_id, 'waiting', title, url, first_seen_at, last_seen_at, content_hash FROM jobs WHERE id = 1`)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at) VALUES (2, 'detailed', '2026-11-05T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort,
		                         max_tokens, duration_ms)
		VALUES (1, '2026-11-05T00:00:00Z', 'score-v1-00000000', 'Company: Acme', 'model', 'low', 1, 1)`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (018): %v", err)
	}

	t.Run("a job without a score was never checked", func(t *testing.T) {
		var verdict sql.NullString
		if err := db.QueryRow(`SELECT relevance_verdict FROM applications WHERE job_id = 2`).Scan(&verdict); err != nil || verdict.Valid {
			t.Errorf("relevance_verdict = %v, err %v; want NULL", verdict, err)
		}
	})

	// Sent back to 'detailed' by hand (docs/queries/redo-*.sql), it is
	// scored again: the check must not drop a job that has a score. It has
	// no predicted score.
	t.Run("a scored job counts as passed, its old call as a scoring call", func(t *testing.T) {
		var state, userMessage string
		var verdict sql.NullString
		var predictedScore sql.NullFloat64
		var attempts, isRelevanceCheck int
		err := db.QueryRow(`
			SELECT a.state, a.relevance_verdict, a.relevance_score, a.relevance_attempts, c.user_message, c.is_relevance_check
			FROM applications a
			JOIN score_calls c ON c.job_id = a.job_id
			WHERE a.job_id = 1`).Scan(&state, &verdict, &predictedScore, &attempts, &userMessage, &isRelevanceCheck)
		if err != nil || state != "scored" || userMessage != "Company: Acme" {
			t.Errorf("old rows: state %q, user_message %q, err %v; want them unchanged", state, userMessage, err)
		}
		if verdict.String != "passed" || predictedScore.Valid || attempts != 0 || isRelevanceCheck != 0 {
			t.Errorf("relevance_verdict %v, relevance_score %v, relevance_attempts %d, is_relevance_check %d; want passed, NULL, 0, 0",
				verdict, predictedScore, attempts, isRelevanceCheck)
		}
	})

	t.Run("the verdicts are dropped, passed and failed", func(t *testing.T) {
		for _, verdict := range []string{"dropped", "passed", "failed"} {
			mustExec(t, db, `UPDATE applications SET relevance_verdict = ? WHERE job_id = 1`, verdict)
		}
		if _, err := db.Exec(`UPDATE applications SET relevance_verdict = 'perhaps' WHERE job_id = 1`); err == nil {
			t.Error("relevance_verdict 'perhaps' was stored, want the CHECK to refuse it")
		}
	})

	t.Run("is_relevance_check is 0 or 1", func(t *testing.T) {
		mustExec(t, db, `UPDATE score_calls SET is_relevance_check = 1 WHERE job_id = 1`)
		if _, err := db.Exec(`UPDATE score_calls SET is_relevance_check = 2 WHERE job_id = 1`); err == nil {
			t.Error("is_relevance_check 2 was stored, want the CHECK to refuse it")
		}
	})
}
