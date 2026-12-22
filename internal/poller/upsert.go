package poller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"gogetjob/internal/source"
	"gogetjob/internal/util"
)

// upsert inserts each job of one company, or updates it if
// (company_id, source_job_id) already exists. Every job it sees gets
// last_seen_at = now, and a job that comes back is listed again
// (delisted_at = NULL). first_seen_at is set only on insert. is_listed
// follows the ATS (0 = hidden on the board, still open). departments and
// offices are stored as JSON arrays, posted_at and employment_type as the
// ATS sends them (employment_type NULL when unknown).
//
// posted_at: a list date fills an empty one. A stored date is replaced
// only when the list's date looks like a repost: within repostWindowDays
// of today (now's day, the "?" in posted_at's CASE) AND at least
// repostMinDaysLater days later. The same rule for every ATS, so the
// upsert never needs to know whether a date is an estimate:
//
//	stored        list says (today 11-22)              result
//	(empty)       11-19                                11-19
//	11-18 exact   11-19 (estimate, 1 day off by zone)  11-18 (< 2 days later)
//	11-18         10-22 ("Posted 30+ Days Ago")        11-18 (earlier)
//	11-01         11-22 ("Posted Today": a repost)     11-22
//	11-18         (empty)                              11-18
//
// After a detail fetch (detail_fetched_at set) the row may hold the
// detail's real places instead of "2 Locations". While the content hash
// stays the same, location and offices keep them. When the hash changes,
// the list's values win and the job goes back to 'new'. An unknown
// employment_type (NULL) from the source never overwrites a known one.
//
// The job's applications row (the work queue) is written in the same
// transaction, right after the job. It returns how many jobs were new and
// how many changed, for the run summary.
func upsert(ctx context.Context, db execer, companyID int64, jobs []source.Job, now string) (upsertCounts, error) {
	var counts upsertCounts
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		if seen[job.SourceJobID] {
			continue // same ID twice in one fetch: keep the first
		}
		seen[job.SourceJobID] = true

		depts, err := util.EncodeList(job.Departments)
		if err != nil {
			return upsertCounts{}, fmt.Errorf("upsert job %s for company %d: departments: %w", job.SourceJobID, companyID, err)
		}
		offices, err := util.EncodeList(job.Offices)
		if err != nil {
			return upsertCounts{}, fmt.Errorf("upsert job %s for company %d: offices: %w", job.SourceJobID, companyID, err)
		}

		var jobID int64 // jobs.id: our row number, what applications.job_id points to
		var firstSeenAt, contentChangedAt string
		// update fetched jobs
		const queryJob = `
			INSERT INTO jobs (company_id, source_job_id, title, location, url,
			                  description, content_hash, first_seen_at, last_seen_at,
			                  content_changed_at, is_listed, departments, offices, posted_at,
			                  employment_type)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (company_id, source_job_id) DO UPDATE SET
			    title        = excluded.title,
			    location     = CASE WHEN detail_fetched_at IS NOT NULL AND content_hash = excluded.content_hash
			        THEN location
			        ELSE excluded.location END,
			    url          = excluded.url,
			    description  = CASE WHEN excluded.description = ''
			        THEN description
			        ELSE excluded.description END,
			    content_changed_at = CASE WHEN content_hash <> excluded.content_hash
			        THEN excluded.content_changed_at
			        ELSE content_changed_at END,
			    content_hash = excluded.content_hash,
			    last_seen_at = excluded.last_seen_at,
			    is_listed    = excluded.is_listed,
			    departments  = excluded.departments,
			    offices      = CASE WHEN detail_fetched_at IS NOT NULL AND content_hash = excluded.content_hash
			        THEN offices
			        ELSE excluded.offices END,
			    posted_at    = CASE
			        WHEN excluded.posted_at = '' THEN posted_at
			        WHEN COALESCE(posted_at, '') = '' THEN excluded.posted_at
			        WHEN julianday(excluded.posted_at) >= julianday(date(?), '-` + repostWindowDays + ` days')
			         AND julianday(excluded.posted_at) >= julianday(posted_at) + ` + repostMinDaysLater + `
			            THEN excluded.posted_at -- a repost
			        ELSE posted_at END, -- also when a date cannot be read (julianday is NULL)
			    employment_type = COALESCE(excluded.employment_type, employment_type),
			    delisted_at  = NULL
			RETURNING id, first_seen_at, content_changed_at`

		err = db.QueryRowContext(ctx, queryJob, companyID, job.SourceJobID, job.Title, job.Location, job.URL,
			job.Description, contentHash(job), now, now, now,
			!job.Hidden, // column is_listed: 1 = shown on the board
			depts, offices, job.PostedAt,
			nullIfEmpty(job.EmploymentType), // NULL = unknown
			now,                             // the "?" in posted_at's CASE: today
		).Scan(&jobID, &firstSeenAt, &contentChangedAt)
		if err != nil {
			return upsertCounts{}, fmt.Errorf("upsert job %s for company %d: %w", job.SourceJobID, companyID, err)
		}
		// update new jobs
		// Work queue, one statement:
		//   - no applications row yet (first-seen job, or one that predates
		//     migration 003) → insert it with state 'new';
		//   - row exists and the content changed → back to 'new', but only
		//     from the Phase 2 states; a notified job stays notified;
		//   - row exists, content unchanged → nothing.
		// In the ON CONFLICT part, a plain column (state) is the stored row.
		changed := contentChangedAt == now // also true for a first-seen job
		_, err = db.ExecContext(ctx, `
			INSERT INTO applications (job_id, state, state_changed_at)
			VALUES (?, 'new', ?)
			ON CONFLICT (job_id) DO UPDATE SET
			    state            = 'new',
			    state_changed_at = excluded.state_changed_at,
			    attempts         = 0,
			    error            = NULL,
			    reason           = NULL,
			    relevance_verdict  = NULL,
			    relevance_score    = NULL,
			    relevance_attempts = 0
			WHERE ? AND state IN ('new', 'kept', 'detailed', 'filtered_out', 'scored')`,
			jobID, now, changed,
		)
		if err != nil {
			return upsertCounts{}, fmt.Errorf("queue job %d for company %d: %w", jobID, companyID, err)
		}

		switch {
		case firstSeenAt == now:
			counts.new++
		case changed:
			counts.changed++
		}
	}
	return counts, nil
}

// The repost rule for posted_at (see upsert). Text, because they go into
// the SQL.
const (
	repostWindowDays   = "10" // the list's date is at most this many days before today
	repostMinDaysLater = "2"  // and this many days later than the stored one: a 1-day time-zone error is no repost
)

// upsertCounts counts what upsert saw: new = first seen in this run,
// changed = seen before, content changed in this run.
type upsertCounts struct {
	new, changed int
}

// contentHash is a fingerprint of the parts of a job a person reads:
// it changes when the title, description or location changes.
// A source whose list has no description sends "" every time, so its
// hash stays the same until the title or location changes.
// The "\x00" separators keep ("ab", "c") and ("a", "bc") apart.
func contentHash(job source.Job) string {
	sum := sha256.Sum256([]byte(job.Title + "\x00" + job.Description + "\x00" + job.Location))
	return hex.EncodeToString(sum[:])
}

// nullIfEmpty turns "" into a SQL NULL, so "unknown" is not stored as an
// empty string.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
