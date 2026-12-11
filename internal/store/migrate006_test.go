package store

// Tests for migration 006 (issue #28): the scores table gets result_json,
// input_tokens, cached_tokens and output_tokens.
//
// 007 was merged before 006. So there are two kinds of database:
//
//	a fresh one             001 002 003 004 005 006 007   (name order)
//	one that had 007 (VM)   001 002 003 004 005 007, then 006
//
// Both must end with the same tables. All data here is made up.

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

const migration006 = "migrations/006_score_result.sql"

// embeddedMigrations lists every embedded migration file, in name order.
func embeddedMigrations(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

// openDBWithout006 returns a database like the VM's before this change:
// every embedded migration except 006 is applied and recorded in
// schema_migrations, also 007 and any later file.
func openDBWithout006(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	mustExec(t, db, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY)`)
	appliedLater := false // a file after 006 was applied, as on the VM
	for _, name := range embeddedMigrations(t) {
		if name == migration006 {
			continue
		}
		body, err := migrationFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, string(body))
		mustExec(t, db, `INSERT INTO schema_migrations (name) VALUES (?)`, name)
		appliedLater = appliedLater || name > migration006
	}
	if !appliedLater {
		t.Fatal("test setup: no migration after 006 was applied; this helper must build a database that already has 007")
	}
	return db
}

// appliedMigrations lists schema_migrations in the order the rows were
// written. schema_migrations is a plain table, so its hidden rowid grows
// with every insert.
func appliedMigrations(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM schema_migrations ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

// tableSQL returns the CREATE TABLE text SQLite keeps for a table.
func tableSQL(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var text string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&text); err != nil {
		t.Fatalf("schema of %s: %v", table, err)
	}
	return text
}

// addScoredJob inserts one company and one job in state 'scored', the
// parent rows a scores row needs.
func addScoredJob(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`)
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 1, 'a1', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-11-02T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at) VALUES (1, 'scored', '2026-11-03T00:00:00Z')`)
}

// tokenColumns are the columns 006 adds to scores.
type tokenColumns struct {
	resultJSON                 sql.NullString
	input, cachedInput, output int
}

// readTokenColumns reads the new columns of one scores row.
func readTokenColumns(t *testing.T, db *sql.DB, scoreID int) tokenColumns {
	t.Helper()
	var c tokenColumns
	err := db.QueryRow(`SELECT result_json, input_tokens, cached_tokens, output_tokens FROM scores WHERE id = ?`, scoreID).
		Scan(&c.resultJSON, &c.input, &c.cachedInput, &c.output)
	if err != nil {
		t.Fatalf("read the new columns of scores row %d: %v", scoreID, err)
	}
	return c
}

// 006 adds the four columns: a new row can store the scorer's whole answer
// and the three token counts. A row that names none of them gets NULL and
// three zeros.
func TestMigrate006_ScoreColumns(t *testing.T) {
	db := openTestDB(t)
	addScoredJob(t, db)

	const answer = `{"summary":"made up"}`
	if _, err := db.Exec(`
		INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version,
		                    result_json, input_tokens, cached_tokens, output_tokens)
		VALUES (1, 1, 7.8, '{}', 'made up', 'fake-model', 'score-test', ?, 5412, 2488, 1301)`, answer); err != nil {
		t.Fatalf("insert a scores row with the new columns: %v", err)
	}
	got := readTokenColumns(t, db, 1)
	if got.resultJSON.String != answer || got.input != 5412 || got.cachedInput != 2488 || got.output != 1301 {
		t.Errorf("new columns = %+v, want %q, 5412, 2488, 1301", got, answer)
	}

	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version)
		VALUES (2, 1, 5, '{}', 'made up', 'fake-model', 'score-test')`)
	got = readTokenColumns(t, db, 2)
	if got.resultJSON.Valid || got.input != 0 || got.cachedInput != 0 || got.output != 0 {
		t.Errorf("row without the new columns = %+v, want result_json NULL and three zeros", got)
	}
}

// A fresh database gets every file, in name order: 006 before 007.
func TestMigrate006_FreshDatabaseAppliesEveryFileInNameOrder(t *testing.T) {
	db := openTestDB(t)

	want := embeddedMigrations(t)
	if !slices.Contains(want, migration006) {
		t.Fatalf("%s is not embedded; embedded: %q", migration006, want)
	}
	if got := appliedMigrations(t, db); !slices.Equal(got, want) {
		t.Errorf("migrations applied, in order:\n got  %q\n want %q", got, want)
	}
}

// 006 on a database that already has 007 (like the VM): Migrate applies
// only 006, after 007. Every row keeps its values; the old scores row gets
// NULL and zeros in the new columns; applications.last_failed_at (from 007)
// is still there with its value.
func TestMigrate006_AfterMigration007(t *testing.T) {
	db := openDBWithout006(t)
	addScoredJob(t, db)
	mustExec(t, db, `UPDATE applications
		SET state = 'kept', error = 'connection reset', attempts = 3, last_failed_at = '2026-11-04T00:00:00Z'
		WHERE job_id = 1`)
	// A scores row in the old shape. No real database has one yet (nothing
	// has scored a job), but 006 must not lose it.
	mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, salary_estimate, model, prompt_version, created_at)
		VALUES (1, 1, 7.8, '{"tech_fit": 8}', 'old reasoning', 'about 100k', 'old-model', 'old-version', '2026-11-05T00:00:00Z')`)
	appliedBefore := appliedMigrations(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (006 after 007): %v", err)
	}

	t.Run("only 006 is applied, as the last one", func(t *testing.T) {
		want := append(slices.Clone(appliedBefore), migration006)
		if got := appliedMigrations(t, db); !slices.Equal(got, want) {
			t.Errorf("migrations applied, in order:\n got  %q\n want %q", got, want)
		}
	})

	t.Run("the old scores row keeps its values", func(t *testing.T) {
		var overall float64
		var categories, reasoning, salaryEstimate, model, promptVersion, createdAt string
		err := db.QueryRow(`SELECT overall, categories, reasoning, salary_estimate, model, prompt_version, created_at
			FROM scores WHERE id = 1 AND job_id = 1`).
			Scan(&overall, &categories, &reasoning, &salaryEstimate, &model, &promptVersion, &createdAt)
		if err != nil {
			t.Fatalf("read the old scores row: %v", err)
		}
		if overall != 7.8 || categories != `{"tech_fit": 8}` || reasoning != "old reasoning" || salaryEstimate != "about 100k" ||
			model != "old-model" || promptVersion != "old-version" || createdAt != "2026-11-05T00:00:00Z" {
			t.Errorf("old scores row changed: %v, %q, %q, %q, %q, %q, %q",
				overall, categories, reasoning, salaryEstimate, model, promptVersion, createdAt)
		}
		got := readTokenColumns(t, db, 1)
		if got.resultJSON.Valid || got.input != 0 || got.cachedInput != 0 || got.output != 0 {
			t.Errorf("new columns of the old row = %+v, want result_json NULL and three zeros", got)
		}
	})

	t.Run("the applications row keeps last_failed_at", func(t *testing.T) {
		var state, errorText, lastFailedAt string
		var attempts int
		err := db.QueryRow(`SELECT state, error, attempts, last_failed_at FROM applications WHERE job_id = 1`).
			Scan(&state, &errorText, &attempts, &lastFailedAt)
		if err != nil {
			t.Fatalf("read the applications row (is last_failed_at gone?): %v", err)
		}
		if state != "kept" || errorText != "connection reset" || attempts != 3 || lastFailedAt != "2026-11-04T00:00:00Z" {
			t.Errorf("applications row changed: %q, %q, %d, %q", state, errorText, attempts, lastFailedAt)
		}
	})

	t.Run("no foreign key is broken", func(t *testing.T) {
		rows, err := db.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if rows.Next() {
			t.Error("PRAGMA foreign_key_check returned a row, want none")
		}
	})
}

// Both kinds of database end with the same columns in scores and in
// applications, whatever order 006 and 007 ran in.
func TestMigrate006_SameSchemaInBothOrders(t *testing.T) {
	fresh := openTestDB(t)
	upgraded := openDBWithout006(t)
	if err := Migrate(upgraded); err != nil {
		t.Fatalf("Migrate (006 after 007): %v", err)
	}

	for _, table := range []string{"scores", "applications"} {
		wantColumns := strings.Join(columnNames(t, fresh, table), ", ")
		if got := strings.Join(columnNames(t, upgraded, table), ", "); got != wantColumns {
			t.Errorf("columns of %s differ:\n 006 after 007: %s\n fresh:         %s", table, got, wantColumns)
		}
	}
}

// columnNames lists the columns of a table, in the table's own order.
func columnNames(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatalf("table %s has no columns (does it exist?)", table)
	}
	return names
}

// Running Migrate again changes nothing: 006 is recorded and is not applied
// twice (a second ADD COLUMN would fail with "duplicate column name").
func TestMigrate006_Idempotent(t *testing.T) {
	db := openDBWithout006(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	appliedOnce, schemaOnce := appliedMigrations(t, db), tableSQL(t, db, "scores")

	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	if got := appliedMigrations(t, db); !slices.Equal(got, appliedOnce) {
		t.Errorf("schema_migrations changed on the second Migrate: %q -> %q", appliedOnce, got)
	}
	if got := tableSQL(t, db, "scores"); got != schemaOnce {
		t.Errorf("scores schema changed on the second Migrate:\n%s\n--- now ---\n%s", schemaOnce, got)
	}
}
