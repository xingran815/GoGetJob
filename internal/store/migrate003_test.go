package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// migrateUpTo applies the embedded migrations whose file names sort before
// stop (e.g. "migrations/003"), the way Migrate does, so a test can put
// rows into an old schema and then run Migrate for the rest.
func migrateUpTo(t *testing.T, db *sql.DB, stop string) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE schema_migrations (name TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"migrations/001_init.sql", "migrations/002_is_listed.sql",
		"migrations/003_match_states.sql"} {
		if name >= stop {
			break
		}
		sqlText, err := migrationFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(sqlText)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (name) VALUES (?)`, name); err != nil {
			t.Fatal(err)
		}
	}
}

// 003 accepts the new states and rejects unknown ones.
func TestMigrate003_ApplicationStates(t *testing.T) {
	db := openTestDB(t)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`)

	for i, state := range []string{"new", "detailed", "filtered_out", "scored", "notified",
		"approved", "applying", "submitted", "failed", "skipped"} {
		jobID := i + 1
		mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
			VALUES (?, 1, ?, 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, jobID, state)
		if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (?, ?, '2026-01-01T00:00:00Z')`,
			jobID, state); err != nil {
			t.Errorf("state %q rejected: %v", state, err)
		}
	}

	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (100, 1, 'bogus', 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	if _, err := db.Exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (100, 'bogus', '2026-01-01T00:00:00Z')`); err == nil {
		t.Error("state 'bogus' accepted, want CHECK error")
	}

	// New columns: attempts defaults to 0, reason and error to NULL.
	var attempts int
	var reason, errText sql.NullString
	if err := db.QueryRow(`SELECT attempts, reason, error FROM applications WHERE job_id = 1`).
		Scan(&attempts, &reason, &errText); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || reason.Valid || errText.Valid {
		t.Errorf("defaults: attempts=%d reason=%v error=%v, want 0, NULL, NULL", attempts, reason, errText)
	}
}

// 003 on a DB that already has jobs and applications (like the VM):
// rows are kept, content_changed_at is filled, listed jobs without an
// applications row are queued as 'new', delisted jobs are not.
func TestMigrate003_ExistingData(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrateUpTo(t, db, "migrations/003")

	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`)
	insertJob := `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash,
		first_seen_at, last_seen_at, delisted_at) VALUES (?, 1, ?, 't', 'u', 'h', ?, '2026-02-01T00:00:00Z', ?)`
	mustExec(t, db, insertJob, 1, "listed", "2026-01-01T00:00:00Z", nil)
	mustExec(t, db, insertJob, 2, "delisted", "2026-01-02T00:00:00Z", "2026-02-01T00:00:00Z")
	mustExec(t, db, insertJob, 3, "scored", "2026-01-03T00:00:00Z", nil)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at, error)
		VALUES (3, 'scored', '2026-01-05T00:00:00Z', 'old error')`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// content_changed_at = first_seen_at for every existing job.
	var mismatched int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE content_changed_at IS NOT first_seen_at`).Scan(&mismatched); err != nil {
		t.Fatal(err)
	}
	if mismatched != 0 {
		t.Errorf("%d jobs have content_changed_at != first_seen_at", mismatched)
	}

	state := func(jobID int) string {
		t.Helper()
		var s string
		err := db.QueryRow(`SELECT state FROM applications WHERE job_id = ?`, jobID).Scan(&s)
		if err == sql.ErrNoRows {
			return "(no row)"
		}
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := state(1); got != "new" {
		t.Errorf("listed job: state = %s, want new (queued once)", got)
	}
	if got := state(2); got != "(no row)" {
		t.Errorf("delisted job: state = %s, want no applications row", got)
	}

	// The existing row is copied as it was.
	var s, changed string
	var errText sql.NullString
	var attempts int
	if err := db.QueryRow(`SELECT state, state_changed_at, error, attempts FROM applications WHERE job_id = 3`).
		Scan(&s, &changed, &errText, &attempts); err != nil {
		t.Fatal(err)
	}
	if s != "scored" || changed != "2026-01-05T00:00:00Z" || errText.String != "old error" || attempts != 0 {
		t.Errorf("copied row = %s, %s, %v, %d; want scored, 2026-01-05T00:00:00Z, old error, 0",
			s, changed, errText, attempts)
	}

	// The new job columns exist.
	if _, err := db.Exec(`UPDATE jobs SET departments = '[]', offices = '[]', posted_at = '', employment_type = NULL`); err != nil {
		t.Errorf("new jobs columns: %v", err)
	}
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}
