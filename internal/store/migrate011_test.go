package store

// Tests for migration 011 (issue #25): the column companies.last_error.
// All data here is made up.

import (
	"database/sql"
	"testing"
)

// 011 on a database that already holds companies with jobs (like the VM):
// every company keeps its values, the rows of the child tables still point
// at it, and last_error starts as NULL.
func TestMigrate011_LastErrorOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/011")
	insertCompany := `INSERT INTO companies (id, name, ats, ats_slug, careers_url, active,
		                       last_polled_at, last_success_at, consecutive_failures, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	mustExec(t, db, insertCompany, 7, "Acme Compute", "personio", "acme", "https://example.com/careers", 1,
		"2026-12-05T10:00:00Z", "2026-12-01T09:30:00Z", 221, "2026-11-01T08:30:00Z")
	mustExec(t, db, insertCompany, 9, "Beta Cloud", "lever", "beta", nil, 0,
		nil, nil, 0, "2026-11-02T09:45:00Z")
	mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, 7, 'a1', 't', 'u', 'h', '2026-11-01T00:00:00Z', '2026-12-01T09:30:00Z')`)
	mustExec(t, db, `INSERT INTO company_info (company_id, summary, fetched_at) VALUES (7, 'GPU cloud', '2026-11-10T00:00:00Z')`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (011): %v", err)
	}

	type companyRow struct {
		name, ats, slug                       string
		careersURL                            sql.NullString
		active                                int
		lastPolledAt, lastSuccessAt           sql.NullString
		consecutiveFailures                   int
		createdAt                             string
		lastError                             sql.NullString
		jobsOfCompany, companyInfosPointingAt int
	}
	text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	want := map[int]companyRow{
		7: {"Acme Compute", "personio", "acme", text("https://example.com/careers"), 1,
			text("2026-12-05T10:00:00Z"), text("2026-12-01T09:30:00Z"), 221, "2026-11-01T08:30:00Z", sql.NullString{}, 1, 1},
		9: {"Beta Cloud", "lever", "beta", sql.NullString{}, 0,
			sql.NullString{}, sql.NullString{}, 0, "2026-11-02T09:45:00Z", sql.NullString{}, 0, 0},
	}
	for id, wantRow := range want {
		var got companyRow
		err := db.QueryRow(`
			SELECT name, ats, ats_slug, careers_url, active, last_polled_at, last_success_at,
			       consecutive_failures, created_at, last_error,
			       (SELECT COUNT(*) FROM jobs WHERE company_id = companies.id),
			       (SELECT COUNT(*) FROM company_info WHERE company_id = companies.id)
			FROM companies
			WHERE id = ?`, id).
			Scan(&got.name, &got.ats, &got.slug, &got.careersURL, &got.active, &got.lastPolledAt, &got.lastSuccessAt,
				&got.consecutiveFailures, &got.createdAt, &got.lastError, &got.jobsOfCompany, &got.companyInfosPointingAt)
		if err != nil {
			t.Fatalf("read company %d: %v", id, err)
		}
		if got != wantRow {
			t.Errorf("company %d after 011:\n got  %+v\n want %+v", id, got, wantRow)
		}
	}

	var companies, brokenReferences int
	if err := db.QueryRow(`SELECT COUNT(*), (SELECT COUNT(*) FROM pragma_foreign_key_check) FROM companies`).
		Scan(&companies, &brokenReferences); err != nil {
		t.Fatal(err)
	}
	if companies != len(want) || brokenReferences != 0 {
		t.Errorf("%d companies and %d broken foreign keys, want %d and 0", companies, brokenReferences, len(want))
	}
}
