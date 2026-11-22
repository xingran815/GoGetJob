package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// openTestDB opens a fresh, migrated database in a temp dir.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func TestOpenSetsPragmas(t *testing.T) {
	db := openTestDB(t)

	tests := []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"busy_timeout", "5000"},
		{"foreign_keys", "1"},
	}
	for _, tt := range tests {
		var got string
		if err := db.QueryRow("PRAGMA " + tt.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", tt.pragma, err)
		}
		if got != tt.want {
			t.Errorf("PRAGMA %s = %q, want %q", tt.pragma, got, tt.want)
		}
	}
}

func TestOpenCreatesParentDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "nested", "test.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open with missing parent dir: %v", err)
	}
	db.Close()
}

func TestMigrateCreatesTables(t *testing.T) {
	db := openTestDB(t)

	for _, table := range []string{"companies", "jobs", "scores", "applications", "feedback", "company_info"} {
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("table %s missing", table)
		}
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := openTestDB(t) // already migrated once

	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	var applied, files int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob("migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	files = len(names)
	if applied != files {
		t.Errorf("schema_migrations has %d rows, want %d (one per file)", applied, files)
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	db := openTestDB(t)

	_, err := db.Exec(`INSERT INTO jobs (company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (999, 'x', 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	if err == nil {
		t.Fatal("insert job with unknown company_id succeeded, want foreign key error")
	}
}

// The poller upserts on (company_id, source_job_id); that needs this
// UNIQUE constraint to exist.
func TestJobsUniquePerCompany(t *testing.T) {
	db := openTestDB(t)

	if _, err := db.Exec(`INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO jobs (company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, '42', 't', 'u', 'h', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`
	if _, err := db.Exec(insert); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if _, err := db.Exec(insert); err == nil {
		t.Fatal("duplicate (company_id, source_job_id) accepted, want UNIQUE error")
	}
}

func TestCompaniesRejectUnknownATS(t *testing.T) {
	db := openTestDB(t)

	_, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', 'workday', 'acme')`)
	if err == nil {
		t.Fatal("ats = 'workday' accepted, want CHECK error")
	}
}

// poll and serve open the same file from two processes. Two *sql.DB
// handles on one file stand in for that: a write through one must be
// visible through the other.
func TestTwoHandlesShareFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := Migrate(writer); err != nil {
		t.Fatal(err)
	}
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if _, err := writer.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', 'greenhouse', 'acme')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM companies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("reader sees %d companies, want 1", n)
	}
}
