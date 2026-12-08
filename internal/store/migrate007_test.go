package store

import (
	"database/sql"
	"testing"
)

// 007 on a DB that already has a stuck job (like the VM): the row keeps its
// values, and the new column last_failed_at is NULL ("failed before this
// migration"), so the detail stage gives the job new tries in the first run.
func TestMigrate007_ExistingData(t *testing.T) {
	db := openDBBefore(t, "migrations/007")

	// made up: one stuck job (3 failed attempts)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'workday', 'acme/wd1/Careers')`)
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 1, 'a1', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-11-02T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at, error, attempts)
		VALUES (1, 'kept', '2026-11-03T00:00:00Z', 'connection reset', 3)`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var state, errorText string
	var attempts int
	var lastFailedAt sql.NullString
	err := db.QueryRow(`SELECT state, error, attempts, last_failed_at FROM applications WHERE job_id = 1`).
		Scan(&state, &errorText, &attempts, &lastFailedAt)
	if err != nil {
		t.Fatalf("read the application: %v", err)
	}
	if state != "kept" || errorText != "connection reset" || attempts != 3 || lastFailedAt.Valid {
		t.Errorf("after 007: state=%q error=%q attempts=%d last_failed_at=%v, want kept, 'connection reset', 3, NULL",
			state, errorText, attempts, lastFailedAt)
	}
}
