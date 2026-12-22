package store

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

// openDBBefore returns a database that has every embedded migration
// before stop (like "migrations/005") applied, and recorded in schema_migrations, so a test can put
// rows into the old schema and then run Migrate for the rest. (migrateUpTo in
// migrate003_test.go only knows 001 and 002.)
func openDBBefore(t *testing.T, stop string) *sql.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	mustExec(t, db, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY)`)
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	for _, name := range names {
		if name >= stop {
			break
		}
		applyMigration(t, db, name)
	}
	return db
}

// applyMigration applies one migration file, e.g. "migrations/014_progress.sql",
// and records it as Migrate does.
func applyMigration(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	body, err := migrationFiles.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, string(body))
	mustExec(t, db, `INSERT INTO schema_migrations (name) VALUES (?)`, name)
}

// companyIndexes lists the names of all indexes on companies, sorted.
func companyIndexes(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'companies'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

// 005 accepts the new ATS names and still rejects unknown ones.
func TestMigrate005_ATSNames(t *testing.T) {
	db := openTestDB(t)

	for _, ats := range []string{"greenhouse", "lever", "ashby", "custom",
		"smartrecruiters", "personio", "workday", "jsonld"} {
		if _, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', ?, 'acme')`, ats); err != nil {
			t.Errorf("ats %q rejected: %v", ats, err)
		}
	}
	for _, ats := range []string{"bogus", "", "Personio"} {
		if _, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', ?, 'other')`, ats); err == nil {
			t.Errorf("ats %q accepted, want CHECK error", ats)
		}
	}
}

// 005 on a DB that already has companies and jobs (like the VM): every
// company column and id is unchanged, the jobs still join to their company,
// no foreign key is broken, UNIQUE still works, the indexes are still there.
func TestMigrate005_ExistingData(t *testing.T) {
	db := openDBBefore(t, "migrations/005")

	// Non-default values in every column of companies.
	mustExec(t, db, `INSERT INTO companies
		(id, name, ats, ats_slug, careers_url, active, last_polled_at, last_success_at, consecutive_failures, created_at)
		VALUES (7, 'Acme Compute', 'greenhouse', 'acme', 'https://example.com/careers', 0,
		        '2026-11-20T10:00:00Z', '2026-11-19T09:00:00Z', 3, '2026-10-01T08:30:00Z')`)
	mustExec(t, db, `INSERT INTO companies
		(id, name, ats, ats_slug, careers_url, active, last_polled_at, last_success_at, consecutive_failures, created_at)
		VALUES (9, 'Beta Cloud', 'lever', 'beta', NULL, 1,
		        NULL, '2026-11-21T01:02:03Z', 5, '2026-10-02T09:45:00Z')`)
	// Jobs and company_info reference the companies.
	insertJob := `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-11-02T00:00:00Z')`
	mustExec(t, db, insertJob, 1, 7, "a1")
	mustExec(t, db, insertJob, 2, 7, "a2")
	mustExec(t, db, insertJob, 3, 9, "b1")
	mustExec(t, db, `INSERT INTO company_info (company_id, summary, size, stage, fetched_at)
		VALUES (7, 'GPU cloud', '50-200', 'series B', '2026-11-10T00:00:00Z')`)

	indexesBefore := companyIndexes(t, db)
	if len(indexesBefore) == 0 {
		t.Fatal("test setup: companies has no index before 005 (UNIQUE should create one)")
	}

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Every column of every company, as it was.
	type company struct {
		id              int
		name, ats, slug string
		careersURL      sql.NullString
		active          int
		polled, success sql.NullString
		failures        int
		createdAt       string
	}
	read := func(id int) company {
		t.Helper()
		var c company
		err := db.QueryRow(`SELECT id, name, ats, ats_slug, careers_url, active, last_polled_at,
			last_success_at, consecutive_failures, created_at FROM companies WHERE id = ?`, id).
			Scan(&c.id, &c.name, &c.ats, &c.slug, &c.careersURL, &c.active, &c.polled, &c.success, &c.failures, &c.createdAt)
		if err != nil {
			t.Fatalf("read company %d: %v", id, err)
		}
		return c
	}
	c7 := read(7)
	if c7.name != "Acme Compute" || c7.ats != "greenhouse" || c7.slug != "acme" ||
		c7.careersURL.String != "https://example.com/careers" || !c7.careersURL.Valid ||
		c7.active != 0 || c7.polled.String != "2026-11-20T10:00:00Z" ||
		c7.success.String != "2026-11-19T09:00:00Z" || c7.failures != 3 ||
		c7.createdAt != "2026-10-01T08:30:00Z" {
		t.Errorf("company 7 changed: %+v", c7)
	}
	c9 := read(9)
	if c9.name != "Beta Cloud" || c9.ats != "lever" || c9.slug != "beta" ||
		c9.careersURL.Valid || c9.active != 1 || c9.polled.Valid ||
		c9.success.String != "2026-11-21T01:02:03Z" || c9.failures != 5 ||
		c9.createdAt != "2026-10-02T09:45:00Z" {
		t.Errorf("company 9 changed: %+v", c9)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM companies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d companies after Migrate, want 2", n)
	}

	// The jobs still join to their company, and none was lost.
	var joined int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs j JOIN companies c ON c.id = j.company_id
		WHERE (j.id IN (1, 2) AND c.name = 'Acme Compute') OR (j.id = 3 AND c.name = 'Beta Cloud')`).Scan(&joined); err != nil {
		t.Fatal(err)
	}
	if joined != 3 {
		t.Errorf("%d jobs join to the right company, want 3", joined)
	}
	var infoSummary string
	if err := db.QueryRow(`SELECT i.summary FROM company_info i JOIN companies c ON c.id = i.company_id
		WHERE c.name = 'Acme Compute'`).Scan(&infoSummary); err != nil || infoSummary != "GPU cloud" {
		t.Errorf("company_info lost or detached: %q, %v", infoSummary, err)
	}

	// No row points to a missing parent.
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Error("PRAGMA foreign_key_check returned a row, want none")
	}

	// UNIQUE (ats, ats_slug) still works...
	if _, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Dup', 'greenhouse', 'acme')`); err == nil {
		t.Error("duplicate (ats, ats_slug) accepted, want UNIQUE error")
	}
	// ...but the same slug on another ATS is fine, and the new ATS works.
	if _, err := db.Exec(`INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', 'personio', 'acme')`); err != nil {
		t.Errorf("personio company rejected after upgrade: %v", err)
	}

	// New rows still get the defaults.
	var active, failures int
	var createdAt string
	if err := db.QueryRow(`SELECT active, consecutive_failures, created_at FROM companies WHERE ats = 'personio'`).
		Scan(&active, &failures, &createdAt); err != nil {
		t.Fatal(err)
	}
	if active != 1 || failures != 0 || createdAt == "" {
		t.Errorf("defaults: active=%d failures=%d created_at=%q, want 1, 0, non-empty", active, failures, createdAt)
	}

	// Every index that existed on companies before still exists.
	indexesAfter := companyIndexes(t, db)
	for _, name := range indexesBefore {
		if !slices.Contains(indexesAfter, name) {
			t.Errorf("index %q is gone after Migrate (now: %q)", name, indexesAfter)
		}
	}
}

// Running Migrate again changes nothing: 005 is recorded and is not applied
// twice.
func TestMigrate005_Idempotent(t *testing.T) {
	db := openDBBefore(t, "migrations/005")
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug, active, consecutive_failures)
		VALUES (4, 'Acme', 'ashby', 'acme', 0, 2)`)
	if err := Migrate(db); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}

	snapshot := func() (names []string, name string, active, failures int, schema string) {
		t.Helper()
		rows, err := db.Query(`SELECT name FROM schema_migrations ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		if err := db.QueryRow(`SELECT name, active, consecutive_failures FROM companies WHERE id = 4`).
			Scan(&name, &active, &failures); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'companies'`).Scan(&schema); err != nil {
			t.Fatal(err)
		}
		return
	}
	n1, name1, a1, f1, s1 := snapshot()

	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	n2, name2, a2, f2, s2 := snapshot()

	if !slices.Equal(n1, n2) {
		t.Errorf("schema_migrations changed: %q -> %q", n1, n2)
	}
	if name1 != name2 || a1 != a2 || f1 != f2 || a2 != 0 || f2 != 2 {
		t.Errorf("company 4 changed: %s/%d/%d -> %s/%d/%d", name1, a1, f1, name2, a2, f2)
	}
	if s1 != s2 {
		t.Errorf("companies schema changed on the second Migrate:\n%s\n--- now ---\n%s", s1, s2)
	}
}
