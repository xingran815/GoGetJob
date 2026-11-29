package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// 004 accepts the new state 'kept', still rejects unknown states, and adds
// jobs.detail_fetched_at (NULL = never fetched).
func TestMigrate004_KeptState(t *testing.T) {
	db := openTestDB(t)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`) // made up
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 1, 'a', 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)

	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (1, 'kept', '2026-01-01T00:00:00Z')`); err != nil {
		t.Errorf("state 'kept' rejected: %v", err)
	}
	if _, err := db.Exec(`UPDATE applications SET state = 'bogus' WHERE job_id = 1`); err == nil {
		t.Error("state 'bogus' accepted, want CHECK error")
	}

	var detailFetchedAt sql.NullString
	if err := db.QueryRow(`SELECT detail_fetched_at FROM jobs WHERE id = 1`).Scan(&detailFetchedAt); err != nil {
		t.Fatal(err)
	}
	if detailFetchedAt.Valid {
		t.Errorf("detail_fetched_at = %q, want NULL", detailFetchedAt.String)
	}
}

// 004 on a DB that already has applications rows (like the VM): every row
// keeps its state, reason, error and attempts; the state index is back.
func TestMigrate004_ExistingData(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrateUpTo(t, db, "migrations/004")

	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`) // made up
	states := []string{"new", "detailed", "filtered_out", "scored"}
	for i, state := range states {
		jobID := i + 1
		mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
			VALUES (?, 1, ?, 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, jobID, state)
		mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at, error, reason, attempts)
			VALUES (?, ?, '2026-01-02T00:00:00Z', 'old error', 'old reason', 2)`, jobID, state)
	}

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	for i, want := range states {
		var state, changedAt, errText, reason string
		var attempts int
		if err := db.QueryRow(`SELECT state, state_changed_at, error, reason, attempts FROM applications WHERE job_id = ?`, i+1).
			Scan(&state, &changedAt, &errText, &reason, &attempts); err != nil {
			t.Fatalf("job %d: %v", i+1, err)
		}
		if state != want || changedAt != "2026-01-02T00:00:00Z" || errText != "old error" || reason != "old reason" || attempts != 2 {
			t.Errorf("job %d: got (%s, %s, %s, %s, %d), want the row unchanged with state %s",
				i+1, state, changedAt, errText, reason, attempts, want)
		}
	}

	var indexes int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_applications_state'`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if indexes != 1 {
		t.Errorf("idx_applications_state: %d indexes, want 1", indexes)
	}
}

// 004 on a DB that already ran 005 (the order every existing DB sees,
// because 005 was merged first): Migrate applies only 004, every row
// survives, and no foreign key is left dangling.
func TestMigrate004_AfterMigration005(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrateUpTo(t, db, "migrations/004") // 001 to 003
	const migration005 = "migrations/005_more_ats.sql"
	sqlText, err := migrationFiles.ReadFile(migration005)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, string(sqlText))
	mustExec(t, db, `INSERT INTO schema_migrations (name) VALUES (?)`, migration005)

	// made up; 'personio' is an ATS name that only 005 allows
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'personio', 'acme')`)
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 1, 'a', 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at) VALUES (1, 'detailed', '2026-01-02T00:00:00Z')`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (004 after 005): %v", err)
	}

	var state string
	if err := db.QueryRow(`SELECT state FROM applications WHERE job_id = 1`).Scan(&state); err != nil || state != "detailed" {
		t.Errorf("applications row: state = %q, err = %v, want detailed", state, err)
	}
	mustExec(t, db, `UPDATE applications SET state = 'kept' WHERE job_id = 1`)
	mustExec(t, db, `UPDATE jobs SET detail_fetched_at = '2026-01-03T00:00:00Z' WHERE id = 1`)

	var ats string
	if err := db.QueryRow(`SELECT ats FROM companies WHERE id = 1`).Scan(&ats); err != nil || ats != "personio" {
		t.Errorf("companies row: ats = %q, err = %v, want personio", ats, err)
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Error("PRAGMA foreign_key_check reports a dangling row, want none")
	}
}
