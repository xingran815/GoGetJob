package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/util"
)

// DefaultDetailMaxPerRun is the cap of detail requests in one run, used
// when the config file does not set detail.max_per_run.
const DefaultDetailMaxPerRun = 50

// maxDetailAttempts is how many failed requests a job gets. After that the
// stage leaves it 'kept' and counts it as stuck, until its content changes
// (the upsert then sets attempts back to 0).
const maxDetailAttempts = 3

// DetailConfig is what the detail stage needs for one run.
type DetailConfig struct {
	Sources        map[string]source.Source // keyed by companies.ats, e.g. "greenhouse"
	MaxPerRun      int                      // most detail requests in one run; 0 = none
	RequestTimeout time.Duration            // deadline of one detail request; must be > 0
	// The pre-filter's rules for what a detail may bring new (see
	// decideAfterDetail). Empty = drop nothing, as without prefilter.yaml.
	EmploymentTypeDrop []string      // as PrefilterConfig.EmploymentTypeDrop, e.g. "Intern"
	Location           LocationWords // the words to judge a new location
}

// keptJob is one job waiting in state 'kept', with what the stage needs
// to decide about a request and to make it.
type keptJob struct {
	ID               int64  // jobs.id
	ATS              string // companies.ats: the key into DetailConfig.Sources
	Slug             string // companies.ats_slug: the board name
	SourceJobID      string // the job's id inside the ATS
	URL              string // the job's public page
	Location         string // the job's location, as saved in jobs.location
	EmploymentType   string // as saved in jobs.employment_type; "" = unknown (Workday's list)
	Attempts         int    // failed detail requests so far
	ContentChangedAt string // UTC RFC 3339
	DetailFetchedAt  string // UTC RFC 3339; "" = never fetched
}

// detailCounts are the numbers of the summary log line (see RunDetail).
type detailCounts struct {
	fetched int
	dropped int // part of fetched: the new employment type or location dropped the job
	failed  int
	waiting int
	stuck   int
}

// loadKeptJobs returns every listed job waiting in state 'kept', in id order.
// A delisted job (delisted_at set) is left alone: nobody can apply to it.
func loadKeptJobs(ctx context.Context, db *sql.DB) ([]keptJob, error) {
	// COALESCE: a NULL detail_fetched_at means "never fetched", read as "".
	// A NULL content_changed_at (no row has one today) is read as "" too,
	// and so are a NULL location and employment_type (missing data).
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, c.ats, c.ats_slug, j.source_job_id, j.url, COALESCE(j.location, ''),
		       COALESCE(j.employment_type, ''), a.attempts, COALESCE(j.content_changed_at, ''), COALESCE(j.detail_fetched_at, '')
		FROM applications a
		JOIN jobs j      ON j.id = a.job_id
		JOIN companies c ON c.id = j.company_id
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		ORDER BY j.id`, stateKept)
	if err != nil {
		return nil, fmt.Errorf("detail: load kept jobs: %w", err)
	}
	defer rows.Close()

	var jobs []keptJob
	for rows.Next() {
		var job keptJob
		if err := rows.Scan(&job.ID, &job.ATS, &job.Slug, &job.SourceJobID, &job.URL, &job.Location,
			&job.EmploymentType, &job.Attempts, &job.ContentChangedAt, &job.DetailFetchedAt); err != nil {
			return nil, fmt.Errorf("detail: load kept jobs: scan: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("detail: load kept jobs: %w", err)
	}
	return jobs, nil
}

// splitByNeedsRequest sorts the jobs into two lists, each still in id order.
// A job needs no request when
//
//   - its source has no FetchDetail: the list already had the description; or
//   - its detail is fresh: fetched at or after the last content change.
func splitByNeedsRequest(jobs []keptJob, sources map[string]source.Source) (jobsToFetch, jobsReady []keptJob) {
	for _, job := range jobs {
		_, hasDetail := detailFetcherFor(sources, job.ATS)
		// Both times are UTC RFC 3339 text, so they compare correctly as strings.
		isFresh := job.DetailFetchedAt != "" && job.DetailFetchedAt >= job.ContentChangedAt
		if !hasDetail || isFresh {
			jobsReady = append(jobsReady, job)
			continue
		}
		jobsToFetch = append(jobsToFetch, job)
	}
	return jobsToFetch, jobsReady
}

// detailFetcherFor returns the source of ats as a DetailFetcher.
// ok is false when the source has no FetchDetail, and also when ats is not
// in sources: a missing map entry is a nil Source, and the type assertion
// on nil is false.
func detailFetcherFor(sources map[string]source.Source, ats string) (fetcher source.DetailFetcher, ok bool) {
	fetcher, ok = sources[ats].(source.DetailFetcher)
	return fetcher, ok
}

// markDetailed moves the jobs from 'kept' to 'detailed' without touching
// their descriptions. attempts and error are cleared, like after a
// successful request: an old failure must not travel on to scoring.
// One transaction: no request happens in between, and one commit is much
// cheaper than one per job.
func markDetailed(ctx context.Context, db *sql.DB, jobs []keptJob, changedAt string) error {
	if len(jobs) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("detail: mark detailed: begin: %w", err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	for _, job := range jobs {
		// "AND state = stateKept": never overwrite a state set since the load.
		if _, err := tx.ExecContext(ctx, `
			UPDATE applications
			SET state = ?, state_changed_at = ?, attempts = 0, error = NULL
			WHERE job_id = ? AND state = ?`,
			stateDetailed, changedAt, job.ID, stateKept); err != nil {
			return fmt.Errorf("detail: mark job %d detailed: %w", job.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("detail: mark detailed: commit: %w", err)
	}
	return nil
}

// fetchDetails asks for the detail of each job, in the order given. For
// one job, the first line that fits wins:
//
//	attempts >= maxDetailAttempts → no request, counted stuck
//	its ATS said slow down        → no request, counted waiting
//	the cap is used up            → no request, counted waiting
//	request works                 → description saved, 'detailed', counted fetched
//	  … and its new type or places drop it → 'filtered_out' with reason, also counted dropped
//	request: ErrRateLimited       → row unchanged; no more requests to that ATS
//	request: any other error      → stays 'kept', attempts + 1, error saved, counted failed
//	request works, but the job is no longer 'kept' → nothing saved, in no counter
//
// Every request sent lowers the cap, also a rate-limited one. The loop
// never stops early at cap 0, so every job gets its line. The one job
// whose request was rate limited is in no counter: it was asked, so it is
// not waiting, and the ATS refused, so it is neither fetched nor failed.
func fetchDetails(ctx context.Context, db *sql.DB, jobs []keptJob, cfg DetailConfig, changedAt string) (detailCounts, error) {
	var counts detailCounts
	requestsLeft := cfg.MaxPerRun
	rateLimitedATS := map[string]bool{} // ATS names that said slow down in this run

	for _, job := range jobs {
		// A cancelled run is not the jobs' fault: stop before blaming them.
		if err := ctx.Err(); err != nil {
			return counts, fmt.Errorf("detail: stopped: %w", err)
		}
		if job.Attempts >= maxDetailAttempts {
			counts.stuck++
			continue
		}
		if rateLimitedATS[job.ATS] || requestsLeft <= 0 {
			counts.waiting++
			continue
		}

		fetcher, _ := detailFetcherFor(cfg.Sources, job.ATS) // ok: checked in splitByNeedsRequest
		requestsLeft--
		detail, err := fetchOneDetail(ctx, fetcher, job, cfg.RequestTimeout)

		// The special error first: errors.Is also sees it inside a wrapped error.
		switch {
		case errors.Is(err, source.ErrRateLimited):
			rateLimitedATS[job.ATS] = true
			log.Printf("match: detail rate limited ats=%s job=%d: no more requests to this ATS in this run", job.ATS, job.ID)
		case err != nil && ctx.Err() != nil:
			return counts, fmt.Errorf("detail: stopped: %w", ctx.Err())
		case err != nil:
			if err := saveDetailFailure(ctx, db, job.ID, err); err != nil {
				return counts, err
			}
			counts.failed++
			log.Printf("match: detail failed job=%d attempt=%d of %d: %v", job.ID, job.Attempts+1, maxDetailAttempts, err)
		default:
			newState, reason := decideAfterDetail(job, detail, cfg)
			saved, err := saveDetail(ctx, db, job, detail, newState, reason, changedAt)
			if err != nil {
				return counts, err
			}
			if !saved {
				log.Printf("match: detail skip job=%d: its state changed since the load, nothing saved", job.ID)
				continue
			}
			counts.fetched++
			// saveDetail has committed: the log never shows a drop that
			// was rolled back. Same line shape as the pre-filter's drops.
			if newState == stateFilteredOut {
				counts.dropped++
				log.Printf("match: detail drop job=%d reason=%s", job.ID, reason)
			}
		}
	}
	return counts, nil
}

// fetchOneDetail makes one detail request with its own deadline. It is a
// function of its own so that defer cancel() runs after each request, not
// at the end of the whole loop. An empty description is an error: saving
// it would mark the job 'detailed' with nothing to score.
func fetchOneDetail(ctx context.Context, fetcher source.DetailFetcher, job keptJob, timeout time.Duration) (source.Detail, error) {
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	detail, err := fetcher.FetchDetail(requestCtx, job.Slug, source.JobRef{SourceJobID: job.SourceJobID, URL: job.URL})
	if err != nil {
		return source.Detail{}, err
	}
	if strings.TrimSpace(detail.Description) == "" {
		return source.Detail{}, errors.New("the source returned an empty description")
	}
	return detail, nil
}

// decideAfterDetail decides the job's next state once its detail is in.
// The detail may bring what the list did not have; only that is judged
// again, with the pre-filter's own steps. Title and departments come from
// the list, so the pre-filter judged them already. It is pure: the saved
// values come from loadKeptJobs, so no DB is needed.
//
//  1. a new employment type ("" saved, "Intern" in the detail) → decideEmploymentType
//  2. a new location ("2 Locations" saved, real places in the detail) → decideLocation
//     a step drops it → 'filtered_out' with its reason; else → 'detailed', reason ""
func decideAfterDetail(job keptJob, detail source.Detail, cfg DetailConfig) (newState, reason string) {
	// 1. Employment type: Workday's list has none, so the pre-filter saw "".
	if newType := changedValue(job.EmploymentType, detail.EmploymentType); newType != "" {
		if result, reason := decideEmploymentType(newType, cfg.EmploymentTypeDrop); result == decisionDrop {
			return stateFilteredOut, reason
		}
	}

	// 2. Location: Workday's list may say only "2 Locations".
	if newLocation := changedValue(job.Location, detail.Location); newLocation != "" {
		if result, reason := decideLocation(newLocation, cfg.Location); result == decisionDrop {
			return stateFilteredOut, reason
		}
	}
	return stateDetailed, ""
}

// changedValue returns the detail's value when it differs from the saved
// one, and "" when the detail has none or the same one.
//
//	saved "2 Locations", detail "Example City; Other City" → "Example City; Other City"
//	saved "Full time",   detail " Full time "              → ""
func changedValue(saved, fromDetail string) string {
	fromDetail = strings.TrimSpace(fromDetail)
	if fromDetail == saved {
		return ""
	}
	return fromDetail
}

// saveDetail stores what a detail request brought and moves the job to
// newState ('detailed' or 'filtered_out', see decideAfterDetail) with
// reason ("" = none). A changed location is stored with its offices; a
// posted date or employment type only when the detail has one. All
// rows change together, in one small transaction, opened only after the
// request has answered. saved is false when the job is no longer 'kept'
// (another run moved it since the load): then nothing is written.
func saveDetail(ctx context.Context, db *sql.DB, job keptJob, detail source.Detail, newState, reason, changedAt string) (saved bool, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("detail: save job %d: begin: %w", job.ID, err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	// 1. State first. "AND state = stateKept": never overwrite a state set
	// since the load. reason: NULL for 'detailed', "location: …" or
	// "employment_type: …" for 'filtered_out', as RunPrefilter writes it.
	result, err := tx.ExecContext(ctx, `
		UPDATE applications
		SET state = ?, reason = ?, state_changed_at = ?, attempts = 0, error = NULL
		WHERE job_id = ? AND state = ?`,
		newState, nullIfEmpty(reason), changedAt, job.ID, stateKept)
	if err != nil {
		return false, fmt.Errorf("detail: save job %d: state: %w", job.ID, err)
	}
	movedRows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("detail: save job %d: state: %w", job.ID, err)
	}
	if movedRows == 0 {
		return false, nil // the deferred Rollback ends the transaction
	}

	// 2. The job's row: places, description, date, type.
	if newLocation := changedValue(job.Location, detail.Location); newLocation != "" {
		// The offices are the same places, one by one. A detail without
		// them leaves the column as the list wrote it (source.Detail: nil =
		// keep the list's value): offices stays nil, and COALESCE keeps it.
		var offices any // nil → SQL NULL → the stored value stays
		if len(detail.Offices) > 0 {
			encoded, err := util.EncodeList(detail.Offices)
			if err != nil {
				return false, fmt.Errorf("detail: save job %d: offices: %w", job.ID, err)
			}
			offices = encoded
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET location = ?, offices = COALESCE(?, offices)
			WHERE id = ?`,
			newLocation, offices, job.ID); err != nil {
			return false, fmt.Errorf("detail: save job %d: update location: %w", job.ID, err)
		}
	}

	// posted_at, employment_type: an empty value (the detail does not know)
	// keeps what the list wrote. NULLIF turns "" into NULL, COALESCE then
	// keeps the stored value.
	if _, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET description     = ?,
		    detail_fetched_at = ?,
		    posted_at       = COALESCE(NULLIF(?, ''), posted_at),
		    employment_type = COALESCE(NULLIF(?, ''), employment_type)
		WHERE id = ?`,
		detail.Description, changedAt,
		strings.TrimSpace(detail.PostedAt), strings.TrimSpace(detail.EmploymentType), job.ID); err != nil {
		return false, fmt.Errorf("detail: save job %d: description: %w", job.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("detail: save job %d: commit: %w", job.ID, err)
	}
	return true, nil
}

// saveDetailFailure records one failed request on the job's row. The job
// stays 'kept' and state_changed_at stays: nothing about its state changed.
func saveDetailFailure(ctx context.Context, db *sql.DB, jobID int64, requestErr error) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET attempts = attempts + 1, error = ?
		WHERE job_id = ? AND state = ?`,
		requestErr.Error(), jobID, stateKept)
	if err != nil {
		return fmt.Errorf("detail: save failure of job %d: %w", jobID, err)
	}
	return nil
}
