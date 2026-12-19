package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrCompanyExists means a company with the same (ats, ats_slug) is already
// in the database.
var ErrCompanyExists = errors.New("company already exists")

// ErrUnknownATS means the ats is not one AddCompany accepts.
var ErrUnknownATS = errors.New("unknown ats")

// knownATS are the ATSs AddCompany accepts. Each must also be allowed by the
// CHECK constraint on companies.ats (last rebuilt in
// migrations/005_more_ats.sql). The schema also allows "custom", left out
// until a source for it exists: such a company would fail every poll.
// "jsonld" is not an ATS but a generic reader for career sites that embed
// schema.org JobPosting blocks.
var knownATS = []string{"greenhouse", "lever", "ashby", "personio", "smartrecruiters", "workday", "jsonld"}

// KnownATS returns the values AddCompany accepts as ats, for a menu.
func KnownATS() []string { return slices.Clone(knownATS) }

// Company is one row of the companies table, as shown by `company list`
// and the web UI.
type Company struct {
	ID                  int64
	Name                string
	ATS                 string
	Slug                string
	Active              bool
	LastPolledAt        sql.NullString // NULL until the first poll
	LastSuccessAt       sql.NullString // NULL until the first successful poll
	ConsecutiveFailures int
	LastError           sql.NullString // why the last fetch failed; NULL = it was fine
	CreatedAt           string         // when the company was added
}

// failingAfter is how long a board may go without a good read before it
// counts as failing (FailingDays).
const failingAfter = 24 * time.Hour

// FailingDays returns for how many full days the company's board has been
// failing; 0 means it does not count as failing. A board is failing when
// the company is active and the last good read is more than 24 hours ago.
// For a board that was never read, the time counts from CreatedAt.
//
//	last good read 23 h ago → 0
//	last good read 25 h ago → 1
//	last good read 99 h ago → 4
//
// The time decides, not ConsecutiveFailures: a 429 does not raise that
// number.
func (c Company) FailingDays(now time.Time) (int, error) {
	if !c.Active {
		return 0, nil
	}
	lastGoodRead := c.CreatedAt
	if c.LastSuccessAt.Valid {
		lastGoodRead = c.LastSuccessAt.String
	}
	readAt, err := time.Parse(time.RFC3339, lastGoodRead)
	if err != nil {
		return 0, fmt.Errorf("company %d: time of the last good read: %w", c.ID, err)
	}
	unreadFor := now.Sub(readAt)
	if unreadFor <= failingAfter {
		return 0, nil
	}
	return int(unreadFor / (24 * time.Hour)), nil
}

// AddCompany inserts an active company and returns its id. An ats not in
// knownATS returns ErrUnknownATS; a duplicate (ats, slug) returns
// ErrCompanyExists.
func AddCompany(ctx context.Context, db *sql.DB, name, ats, slug string) (int64, error) {
	// Checked here, not only by the CHECK constraint, for a readable error.
	if !slices.Contains(knownATS, ats) {
		return 0, fmt.Errorf("add company %s/%s: %w %q (want %s)",
			ats, slug, ErrUnknownATS, ats, strings.Join(knownATS, ", "))
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO companies (name, ats, ats_slug) VALUES (?, ?, ?)
		ON CONFLICT (ats, ats_slug) DO NOTHING`,
		name, ats, slug,
	)
	if err != nil {
		return 0, fmt.Errorf("add company %s/%s: %w", ats, slug, err)
	}
	// DO NOTHING inserts no row on a duplicate, so 0 rows means "exists".
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("add company %s/%s: %w", ats, slug, err)
	}
	if n == 0 {
		return 0, fmt.Errorf("add company %s/%s: %w", ats, slug, ErrCompanyExists)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("add company %s/%s: %w", ats, slug, err)
	}
	return id, nil
}

// companyColumns are the columns of a Company, in the order of companyFields.
const companyColumns = `id, name, ats, ats_slug, active, last_polled_at, last_success_at,
		       consecutive_failures, last_error, created_at`

// companyFields are the Scan targets of companyColumns.
func companyFields(c *Company) []any {
	return []any{&c.ID, &c.Name, &c.ATS, &c.Slug, &c.Active, &c.LastPolledAt, &c.LastSuccessAt,
		&c.ConsecutiveFailures, &c.LastError, &c.CreatedAt}
}

// ListCompanies returns every company, active or not, in id order.
func ListCompanies(ctx context.Context, db *sql.DB) ([]Company, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT `+companyColumns+`
		FROM companies
		ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list companies: %w", err)
	}
	defer rows.Close()

	var companies []Company
	for rows.Next() {
		var c Company
		if err := rows.Scan(companyFields(&c)...); err != nil {
			return nil, fmt.Errorf("list companies: scan: %w", err)
		}
		companies = append(companies, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list companies: %w", err)
	}
	return companies, nil
}

// FindCompany returns the company with this (ats, slug), active or not, or
// nil when there is none.
func FindCompany(ctx context.Context, db *sql.DB, ats, slug string) (*Company, error) {
	var company Company
	err := db.QueryRowContext(ctx, `
		SELECT `+companyColumns+`
		FROM companies
		WHERE ats = ? AND ats_slug = ?`, ats, slug).Scan(companyFields(&company)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find company %s/%s: %w", ats, slug, err)
	}
	return &company, nil
}

// CompanyCounts says what one company has brought so far.
type CompanyCounts struct {
	OpenJobs    int // listed now, the hidden ones too
	AlertedJobs int // jobs with at least one alert that arrived
	LikedJobs   int // jobs whose newest feedback is a like, alerted or not
}

// LoadCompanyCounts returns the counts of every company by its id.
func LoadCompanyCounts(ctx context.Context, db *sql.DB) (map[int64]CompanyCounts, error) {
	// MAX(id) makes SQLite take the verdict of the newest row of the job.
	rows, err := db.QueryContext(ctx, `
		WITH open AS (
		  SELECT company_id, COUNT(*) AS job_count FROM jobs
		  WHERE delisted_at IS NULL
		  GROUP BY company_id
		), alerted AS (
		  SELECT jobs.company_id, COUNT(DISTINCT jobs.id) AS job_count
		  FROM alert_sends JOIN jobs ON jobs.id = alert_sends.job_id
		  WHERE alert_sends.error IS NULL
		  GROUP BY jobs.company_id
		), answers AS (
		  SELECT job_id, verdict, MAX(id) FROM feedback GROUP BY job_id
		), liked AS (
		  SELECT jobs.company_id, COUNT(*) AS job_count
		  FROM answers JOIN jobs ON jobs.id = answers.job_id
		  WHERE answers.verdict = ?
		  GROUP BY jobs.company_id
		)
		SELECT companies.id, COALESCE(open.job_count, 0), COALESCE(alerted.job_count, 0), COALESCE(liked.job_count, 0)
		FROM companies
		LEFT JOIN open    ON open.company_id = companies.id
		LEFT JOIN alerted ON alerted.company_id = companies.id
		LEFT JOIN liked   ON liked.company_id = companies.id`, VerdictLike)
	if err != nil {
		return nil, fmt.Errorf("load company counts: %w", err)
	}
	defer rows.Close()

	countsByCompany := make(map[int64]CompanyCounts)
	for rows.Next() {
		var companyID int64
		var counts CompanyCounts
		if err := rows.Scan(&companyID, &counts.OpenJobs, &counts.AlertedJobs, &counts.LikedJobs); err != nil {
			return nil, fmt.Errorf("load company counts: scan: %w", err)
		}
		countsByCompany[companyID] = counts
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load company counts: %w", err)
	}
	return countsByCompany, nil
}
