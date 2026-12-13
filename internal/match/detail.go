package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"gogetjob/internal/source"
	"gogetjob/internal/util"
)

// DefaultDetailMaxPerRun is the cap of detail requests in one run, used
// when the config file does not set detail.max_per_run. 500 requests take
// 3 to 10 minutes when companies take turns, and about 22 minutes for one
// Workday company's backlog (2.6 s each with SameCompanyDelay): there
// DefaultDetailTimeBudget ends the run first, and the rest wait.
const DefaultDetailMaxPerRun = 500

// DefaultDetailRequestDelay is the pause between two detail requests, used
// when the config file does not set detail.request_delay.
const DefaultDetailRequestDelay = 250 * time.Millisecond

// DefaultDetailSameCompanyDelay is the pause before a detail request when
// the request before went to the same company, or to the same host of a
// source with a host per board (issue #35), used when the config file does
// not set detail.same_company_delay.
const DefaultDetailSameCompanyDelay = 2 * time.Second

// DefaultDetailHostFailuresInARow is how many failed detail requests in a
// row stop a host for the rest of the run (issue #32), used when the
// config file does not set detail.host_failures_in_a_row. A host that is
// down then costs 5 request deadlines and 5 attempts per run, not one of
// each for every job waiting on it.
const DefaultDetailHostFailuresInARow = 5

// DefaultDetailTimeBudget is how long after the run's first detail request
// new requests may start (issue #32), used when the config file does not
// set detail.time_budget. It catches what the stop per host does not: a
// slow host that still answers, or many hosts failing at once.
const DefaultDetailTimeBudget = 10 * time.Minute

// maxDetailAttempts is how many failed requests a job gets. After that the
// stage leaves it 'kept' and counts it as stuck for stuckWait, or until its
// content changes (the upsert then sets attempts back to 0).
const maxDetailAttempts = 3

// stuckWait is how long a stuck job waits after its last failure. Then
// resetStuckJobs gives it maxDetailAttempts new tries.
const stuckWait = 24 * time.Hour

// DetailConfig is what the detail stage needs for one run.
type DetailConfig struct {
	Sources        map[string]source.Source // keyed by companies.ats, e.g. "greenhouse"
	MaxPerRun      int                      // most detail requests in one run; 0 = none
	RequestTimeout time.Duration            // deadline of one detail request; must be > 0
	RequestDelay   time.Duration            // pause between the answer of one request and the next request; 0 = none
	// SameCompanyDelay is the pause instead of RequestDelay when the
	// request before went to the same company, or to the same host of a
	// source with a host per board; the longer one wins.
	SameCompanyDelay time.Duration
	// HostFailuresInARow failed requests in a row stop a host for the rest
	// of the run; a 429 stops it at once. 0 = DefaultDetailHostFailuresInARow.
	HostFailuresInARow int
	// TimeBudget is how long after the run's first request new requests
	// may start; a request already sent may finish. 0 = DefaultDetailTimeBudget.
	TimeBudget time.Duration
	clock      func() time.Time // reads the time for TimeBudget; nil = time.Now. Tests set a fake clock.
	// The pre-filter's rules for what a detail may bring new (see
	// decideAfterDetail). Empty = drop nothing, as without prefilter.yaml.
	EmploymentTypeDrop []string      // as PrefilterConfig.EmploymentTypeDrop, e.g. "Intern"
	Location           LocationWords // the words to judge a new location
}

// keptJob is one job waiting in state 'kept', with what the stage needs
// to decide about a request and to make it.
type keptJob struct {
	ID               int64  // jobs.id
	CompanyID        int64  // companies.id: its companies take turns (orderInTurns)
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

// resetStuckJobs gives every stuck 'kept' job whose last failure is at
// least stuckWait old maxDetailAttempts new tries: attempts = 0. A job
// stuck before migration 007 has no last_failed_at and is reset at once.
// error and last_failed_at stay: they still describe the last failure.
// A delisted job is left alone, as in loadKeptJobs.
//
//	attempts 3, last failure 23 h ago → stays stuck
//	attempts 3, last failure 24 h ago → attempts 0: up to 3 more requests
func resetStuckJobs(ctx context.Context, db *sql.DB, now time.Time) (resetJobs int64, err error) {
	// Both times are UTC RFC 3339 text, so they compare correctly as strings.
	failedBefore := now.Add(-stuckWait).UTC().Format(time.RFC3339)
	result, err := db.ExecContext(ctx, `
		UPDATE applications
		SET attempts = 0
		WHERE state = ?
		  AND attempts >= ?
		  AND (last_failed_at IS NULL OR last_failed_at <= ?)
		  AND job_id IN (SELECT id FROM jobs WHERE delisted_at IS NULL)`,
		stateKept, maxDetailAttempts, failedBefore)
	if err != nil {
		return 0, fmt.Errorf("detail: reset stuck jobs: %w", err)
	}
	resetJobs, err = result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("detail: reset stuck jobs: %w", err)
	}
	return resetJobs, nil
}

// loadKeptJobs returns every listed job waiting in state 'kept', in id order.
// A delisted job (delisted_at set) is left alone: nobody can apply to it.
func loadKeptJobs(ctx context.Context, db *sql.DB) ([]keptJob, error) {
	// COALESCE: a NULL detail_fetched_at means "never fetched", read as "".
	// A NULL content_changed_at (no row has one today) is read as "" too,
	// and so are a NULL location and employment_type (missing data).
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, c.id, c.ats, c.ats_slug, j.source_job_id, j.url, COALESCE(j.location, ''),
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
		if err := rows.Scan(&job.ID, &job.CompanyID, &job.ATS, &job.Slug, &job.SourceJobID, &job.URL, &job.Location,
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
			SET state = ?, state_changed_at = ?, attempts = 0, error = NULL, last_failed_at = NULL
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

// orderInTurns puts the jobs in the order their requests go out: inside
// each ATS its companies take turns, then the ATSs take turns. Inside one
// company the jobs stay in id order. ATSs go by name, companies by id, so
// a run can be repeated. A backlog of one board no longer makes every
// other board wait, and a cap smaller than the backlog is shared.
//
//	in (id order)   A1 A2 A3 A4 B1 B2 (ATS 1)   X1 X2 X3 Y1 (ATS 2)
//	1. companies    A1 B1 A2 B2 A3 A4           X1 Y1 X2 X3
//	2. ATSs         A1 X1 B1 Y1 A2 X2 B2 X3 A3 A4
//
// A stuck job gets no request, so it takes no turn: it goes last, only to
// be counted. Else it would push its company's other jobs past the cap.
func orderInTurns(jobs []keptJob) []keptJob {
	jobsByCompany := map[string]map[int64][]keptJob{} // ATS → companies.id → its jobs, in id order
	var stuckJobs []keptJob
	for _, job := range jobs {
		if job.Attempts >= maxDetailAttempts {
			stuckJobs = append(stuckJobs, job)
			continue
		}
		if jobsByCompany[job.ATS] == nil {
			jobsByCompany[job.ATS] = map[int64][]keptJob{}
		}
		jobsByCompany[job.ATS][job.CompanyID] = append(jobsByCompany[job.ATS][job.CompanyID], job)
	}

	var queuePerATS [][]keptJob
	for _, ats := range slices.Sorted(maps.Keys(jobsByCompany)) {
		companies := jobsByCompany[ats]
		var queuePerCompany [][]keptJob
		for _, companyID := range slices.Sorted(maps.Keys(companies)) {
			queuePerCompany = append(queuePerCompany, companies[companyID])
		}
		queuePerATS = append(queuePerATS, takeTurns(queuePerCompany)) // 1.
	}
	return append(takeTurns(queuePerATS), stuckJobs...) // 2.
}

// takeTurns merges the queues by taking one job from each in turn. An
// empty queue drops out; the others go on.
//
//	[A1 A2 A3] [B1] [C1 C2] → A1 B1 C1 A2 C2 A3
func takeTurns(queues [][]keptJob) []keptJob {
	var merged []keptJob
	for turn := 0; ; turn++ {
		tookOne := false
		for _, queue := range queues {
			if turn < len(queue) {
				merged = append(merged, queue[turn])
				tookOne = true
			}
		}
		if !tookOne {
			return merged
		}
	}
}

// fetchDetails asks for the detail of each job, in the order given. For
// one job, the first line that fits wins:
//
//	attempts >= maxDetailAttempts → no request, counted stuck
//	its host is stopped           → no request, counted waiting
//	the cap is used up            → no request, counted waiting
//	the time budget is used up    → no request, counted waiting
//	request works                 → description saved, 'detailed', counted fetched
//	  … and its new type or places drop it → 'filtered_out' with reason, also counted dropped
//	request: ErrRateLimited       → row unchanged; its host is stopped
//	request: any other error      → stays 'kept', attempts + 1, error saved, counted failed
//	  … and its host's last cfg.HostFailuresInARow requests all failed → its host is stopped
//	request works, but the job is no longer 'kept' → nothing saved, in no counter
//
// A stopped host gets no more requests in this run (issue #32). Each host
// counts its failed requests in a row; any answer sets the count back to 0.
// A 429 is in no count: it stops the host at once. Nothing is saved, so
// the next run asks every host again.
//
// The time budget starts with the first request sent. It is checked after
// the pause, just before a request: no request starts once it is used up.
//
// Every request sent lowers the cap, also a rate-limited one. The loop
// never stops early at cap 0, so every job gets its line. A job whose
// request was rate limited (one per host) is in no counter: it was asked,
// so it is not waiting, and the host refused, so it is neither fetched nor
// failed.
//
// Between two requests it pauses cfg.RequestDelay: not before the first
// one, and not for a job that gets no request (only the job that finds the
// time budget used up has waited its pause). When the request before
// went to the same company, it pauses cfg.SameCompanyDelay if that is
// longer: after the turns (orderInTurns), only a company with jobs left
// over the others has requests in a row. The same goes for the same host
// of a source with a host per board: two Workday sites of one tenant are
// two companies on one host. An ATS-wide host (requestHost gives the ATS
// name) is shared by all its companies, so there only the company counts.
func fetchDetails(ctx context.Context, db *sql.DB, jobs []keptJob, cfg DetailConfig, changedAt string) (detailCounts, error) {
	cfg = withDefaults(cfg)
	var counts detailCounts
	requestsLeft := cfg.MaxPerRun
	stoppedHosts := map[string]bool{}  // hosts that get no more requests in this run (see requestHost)
	failuresInARow := map[string]int{} // host → its failed requests since its last answer
	isBudgetUsedUp := false
	hasSentRequest := false
	var firstRequestAt time.Time   // starts the time budget
	var lastRequestCompanyID int64 // the company of the last request sent
	var lastRequestHost string     // and its host (see requestHost)

	for _, job := range jobs {
		// A cancelled run is not the jobs' fault: stop before blaming them.
		if err := ctx.Err(); err != nil {
			return counts, fmt.Errorf("detail: stopped: %w", err)
		}
		if job.Attempts >= maxDetailAttempts {
			counts.stuck++
			continue
		}
		host := requestHost(cfg.Sources, job)
		if stoppedHosts[host] || requestsLeft <= 0 || isBudgetUsedUp {
			counts.waiting++
			continue
		}

		if hasSentRequest {
			delay := cfg.RequestDelay
			isSameCompany := job.CompanyID == lastRequestCompanyID
			isSameOwnHost := host != job.ATS && host == lastRequestHost
			if isSameCompany || isSameOwnHost {
				delay = max(delay, cfg.SameCompanyDelay)
			}
			if err := pause(ctx, delay); err != nil {
				return counts, fmt.Errorf("detail: stopped: %w", err)
			}
			// After the pause, just before the request: none starts after the budget.
			if cfg.clock().Sub(firstRequestAt) >= cfg.TimeBudget {
				isBudgetUsedUp = true
				log.Printf("match: detail time budget %s used up after %d requests: no more requests in this run",
					cfg.TimeBudget, cfg.MaxPerRun-requestsLeft)
				counts.waiting++
				continue
			}
		}
		if !hasSentRequest {
			firstRequestAt = cfg.clock()
		}
		hasSentRequest = true
		lastRequestCompanyID = job.CompanyID
		lastRequestHost = host
		fetcher, _ := detailFetcherFor(cfg.Sources, job.ATS) // ok: checked in splitByNeedsRequest
		requestsLeft--
		detail, err := fetchOneDetail(ctx, fetcher, job, cfg.RequestTimeout)

		// The special error first: errors.Is also sees it inside a wrapped error.
		switch {
		case errors.Is(err, source.ErrRateLimited):
			stoppedHosts[host] = true
			log.Printf("match: detail rate limited ats=%s host=%s job=%d: no more requests to this host in this run", job.ATS, host, job.ID)
		case err != nil && ctx.Err() != nil:
			return counts, fmt.Errorf("detail: stopped: %w", ctx.Err())
		case err != nil:
			if err := saveDetailFailure(ctx, db, job.ID, err, changedAt); err != nil {
				return counts, err
			}
			counts.failed++
			log.Printf("match: detail failed job=%d attempt=%d of %d: %v", job.ID, job.Attempts+1, maxDetailAttempts, err)
			failuresInARow[host]++
			if failuresInARow[host] >= cfg.HostFailuresInARow {
				stoppedHosts[host] = true
				log.Printf("match: detail host stopped ats=%s host=%s job=%d failures=%d: no more requests to this host in this run; last error: %v",
					job.ATS, host, job.ID, failuresInARow[host], err)
			}
		default:
			failuresInARow[host] = 0 // the host answered: it works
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

// withDefaults returns cfg with the defaults in the fields whose 0 means
// "the default", so the stop per host and the time budget are never off.
func withDefaults(cfg DetailConfig) DetailConfig {
	if cfg.HostFailuresInARow <= 0 {
		cfg.HostFailuresInARow = DefaultDetailHostFailuresInARow
	}
	if cfg.TimeBudget <= 0 {
		cfg.TimeBudget = DefaultDetailTimeBudget
	}
	if cfg.clock == nil {
		cfg.clock = time.Now
	}
	return cfg
}

// requestHost names the host a detail request of job goes to: what a 429
// stops. A source with a host per board (source.HostPerBoard) names it;
// any other source is one host for the whole ATS, named by the ATS.
//
//	workday, slug "acme/wd1/AcmeCareers" → "acme.wd1.myworkdayjobs.com"
//	smartrecruiters, any slug            → "smartrecruiters"
//
// An ATS name has no dot, so it never equals a real host name.
func requestHost(sources map[string]source.Source, job keptJob) string {
	if perBoard, ok := sources[job.ATS].(source.HostPerBoard); ok {
		if host := perBoard.BoardHost(job.Slug); host != "" {
			return host
		}
	}
	return job.ATS
}

// pause waits d, or less when ctx ends first; then it returns ctx's error.
func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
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
		SET state = ?, reason = ?, state_changed_at = ?, attempts = 0, error = NULL, last_failed_at = NULL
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
		// A detail without offices keeps the list's (source.Detail: nil = keep).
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

// saveDetailFailure records one failed request on the job's row; failedAt
// (UTC RFC 3339) starts the wait of a stuck job. The job stays 'kept' and
// state_changed_at stays: nothing about its state changed.
func saveDetailFailure(ctx context.Context, db *sql.DB, jobID int64, requestErr error, failedAt string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET attempts = attempts + 1, error = ?, last_failed_at = ?
		WHERE job_id = ? AND state = ?`,
		requestErr.Error(), failedAt, jobID, stateKept)
	if err != nil {
		return fmt.Errorf("detail: save failure of job %d: %w", jobID, err)
	}
	return nil
}
