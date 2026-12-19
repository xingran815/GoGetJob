// Package poller fetches ATS job postings concurrently and saves the results in the DB.
package poller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"gogetjob/internal/source"
	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

// The mark* functions change only a company that is still active: one that
// was switched off during its fetch stays as `company deactivate` left it.

// errSwitchedOff means the company was switched off during its fetch.
var errSwitchedOff = errors.New("company was switched off during its fetch")

// markSuccess records a successful poll: the company was polled and fetched
// at now, its failure streak is reset and its last error cleared. It returns
// errSwitchedOff when the company is no longer active.
func markSuccess(ctx context.Context, db execer, companyID int64, now string) error {
	result, err := db.ExecContext(ctx, `
		UPDATE companies
		SET last_polled_at = ?, last_success_at = ?, consecutive_failures = 0, last_error = NULL
		WHERE id = ? AND active = 1`,
		now, now, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d polled ok: %w", companyID, err)
	}
	markedCompanies, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark company %d polled ok: %w", companyID, err)
	}
	if markedCompanies == 0 {
		return errSwitchedOff
	}
	return nil
}

// markFailure records a failed poll: the company was polled at now, the
// failure streak grows by one, lastError is stored, and last_success_at is
// left as it was.
func markFailure(ctx context.Context, db execer, companyID int64, now, lastError string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies
		SET last_polled_at = ?, consecutive_failures = consecutive_failures + 1, last_error = ?
		WHERE id = ? AND active = 1`,
		now, lastError, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d poll failed: %w", companyID, err)
	}
	return nil
}

// markPolled records a poll that was neither a success nor the company's
// fault (rate limited): last_polled_at changes and lastError is stored, the
// failure streak and last_success_at are left as they were.
func markPolled(ctx context.Context, db execer, companyID int64, now, lastError string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies SET last_polled_at = ?, last_error = ?
		WHERE id = ? AND active = 1`,
		now, lastError, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d polled: %w", companyID, err)
	}
	return nil
}

// clearLastError is for a good fetch whose save failed: markSuccess was
// rolled back with the save, but the board is not to blame any more.
func clearLastError(ctx context.Context, db execer, companyID int64) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies SET last_error = NULL
		WHERE id = ?`,
		companyID,
	)
	if err != nil {
		return fmt.Errorf("clear last error of company %d: %w", companyID, err)
	}
	return nil
}

// runStats counts what happened in a run, for the summary line at the end.
// Each worker keeps its own, so counting needs no lock; Run adds them up.
type runStats struct {
	ok          int // fetched and saved
	failed      int // fetch failed, or the save failed
	rateLimited int // got a 429; not counted as failed
	jobs        int // jobs fetched by the ok companies
	newJobs     int // first seen in this run
	changedJobs int // seen before, content changed in this run
}

func (s *runStats) add(o runStats) {
	s.ok += o.ok
	s.failed += o.failed
	s.rateLimited += o.rateLimited
	s.jobs += o.jobs
	s.newJobs += o.newJobs
	s.changedJobs += o.changedJobs
}

type company struct {
	Slug string
	ATS  string
	ID   int64
}

// Config holds the settings of a poll run, filled in by main.go.
type Config struct {
	WorkersPerATS int              // most companies of one pool (an ATS, or a JSON-LD site) fetched at the same time
	FetchTimeout  time.Duration    // deadline for one company's fetch (a source.SlowSource names its own)
	RequestDelay  time.Duration    // a worker's pause before each request but its first; 0 = no pause (not a default)
	Now           func() time.Time // clock; nil means time.Now
}

// Defaults for Config fields left empty. DefaultRequestDelay is set by
// main.go when the config file has no poll.request_delay: 0 means no pause.
const (
	DefaultWorkersPerATS = 2               // companies of one pool fetched at the same time
	DefaultFetchTimeout  = 8 * time.Second // deadline for one company's fetch
	DefaultRequestDelay  = time.Second     // a worker's pause before each request but its first
)

// Poller bundles the dependencies (db, sources), the settings (cfg) and the
// time of the current run, so the methods below can read them from p.
type Poller struct {
	db      *sql.DB
	sources map[string]source.Source // keyed by companies.ats
	cfg     Config
	now     string // set at the start of each Run, UTC RFC 3339
}

// New returns a Poller. db and sources are required; cfg fields left
// empty get defaults.
func New(db *sql.DB, sources map[string]source.Source, cfg Config) *Poller {
	if cfg.WorkersPerATS < 1 {
		cfg.WorkersPerATS = DefaultWorkersPerATS
	}
	if cfg.FetchTimeout <= 0 {
		cfg.FetchTimeout = DefaultFetchTimeout // 0 would expire every fetch at once
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Poller{db: db, sources: sources, cfg: cfg}
}

// Run polls every active company once; returns only DB errors. At the end
// it logs a summary and one line per board that fails for a day.
//
// Each pool (an ATS, or one JSON-LD site: groupByPool) has its own queue
// and at most WorkersPerATS workers, so a slow ATS never holds up another:
//
//	companies ─▶ greenhouse queue ─▶ 2 workers
//	          ─▶ workday queue    ─▶ 2 workers
//	          ─▶ lever queue      ─▶ 1 worker (it has 1 company)
func (p *Poller) Run(ctx context.Context) error {
	// load companies from the database
	companies, err := loadCompanies(ctx, p.db)
	if err != nil {
		return err
	}

	// one time for the whole run
	startedAt := p.cfg.Now()
	p.now = startedAt.UTC().Format(time.RFC3339)

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex // guards errs and stats: several workers add to them
		errs  []error
		stats runStats
	)
	for _, pool := range p.groupByPool(companies) {
		// The whole pool goes into its queue at once, so Run never waits
		// for a worker to take one; the workers stop when it is empty.
		queue := make(chan *company, len(pool))
		for _, comp := range pool {
			queue <- comp
		}
		close(queue)

		for range min(p.cfg.WorkersPerATS, len(pool)) {
			wg.Go(func() {
				workerErrs, workerStats := p.handle(ctx, queue)
				mu.Lock()
				errs = append(errs, workerErrs...)
				stats.add(workerStats)
				mu.Unlock()
			})
		}
	}
	wg.Wait()

	// After Wait every worker is done, so stats can be read without the lock.
	log.Printf("poll: %d companies: %d ok, %d failed, %d rate limited, %d jobs fetched, %d new, %d changed",
		len(companies), stats.ok, stats.failed, stats.rateLimited, stats.jobs, stats.newJobs, stats.changedJobs)
	logFailingBoards(ctx, p.db, companies, startedAt)
	return errors.Join(errs...) // nil when there were no errors
}

// logFailingBoards logs one line per polled board that fails for a day at
// now (store.Company.FailingDays). These lines are for the reader of the
// log: they never fail the run, and neither does an error in here.
func logFailingBoards(ctx context.Context, db *sql.DB, polled []company, now time.Time) {
	companies, err := store.ListCompanies(ctx, db)
	if err != nil {
		log.Printf("poll: cannot look for failing boards: %v", err)
		return
	}
	for _, comp := range companies {
		// Added or switched on during the run: nobody has asked its board yet.
		wasPolled := slices.ContainsFunc(polled, func(c company) bool { return c.ID == comp.ID })
		if !wasPolled {
			continue
		}
		failingDays, err := comp.FailingDays(now)
		if err != nil {
			log.Printf("poll: cannot tell whether a board is failing: %v", err)
			continue
		}
		if failingDays > 0 {
			log.Print(describeFailingBoard(comp, failingDays))
		}
	}
}

// describeFailingBoard is the log line of one failing board:
//
//	poll: board failing for 4 days: company 12 personio/acme: last good read 2026-12-01T09:30:00Z: status 404: board not found
//	poll: board failing for 1 day: company 12 personio/acme: never read, added 2026-12-04T09:30:00Z: status 404: board not found
func describeFailingBoard(comp store.Company, failingDays int) string {
	days := "1 day"
	if failingDays > 1 {
		days = fmt.Sprintf("%d days", failingDays)
	}
	lastGoodRead := "never read, added " + comp.CreatedAt
	if comp.LastSuccessAt.Valid {
		lastGoodRead = "last good read " + comp.LastSuccessAt.String
	}
	lastError := "no fetch error stored" // the fetch was fine, but the save failed
	if comp.LastError.Valid {
		lastError = comp.LastError.String
	}
	return fmt.Sprintf("poll: board failing for %s: company %d %s/%s: %s: %s",
		days, comp.ID, comp.ATS, comp.Slug, lastGoodRead, lastError)
}

// loadCompanies returns every active company, in id order.
func loadCompanies(ctx context.Context, db *sql.DB) ([]company, error) {
	// defaultCompanyCap is the expected number of active companies.
	const defaultCompanyCap = 64
	rows, err := db.QueryContext(ctx, `
		SELECT id, ats, ats_slug FROM companies
		WHERE active = 1
		ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("load companies: %w", err)
	}
	defer rows.Close()

	// Capacity guess: the row count isn't known before reading, and
	// append still grows the slice if there are more companies.
	companies := make([]company, 0, defaultCompanyCap)
	for rows.Next() {
		var c company
		if err := rows.Scan(&c.ID, &c.ATS, &c.Slug); err != nil {
			return nil, fmt.Errorf("load companies: scan: %w", err)
		}
		companies = append(companies, c)
	}
	// Next returns false on the end of rows AND on an error mid-way;
	// only Err tells the two apart.
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load companies: %w", err)
	}
	return companies, nil
}

// groupByPool splits companies into their worker pools, each in the order
// given (id order). A pool is named after the ATS, or after the board's own
// pool when the source names one (source.PoolNamer: JSON-LD, one pool per
// site). A company without a source gets its ATS; its fetch fails.
func (p *Poller) groupByPool(companies []company) map[string][]*company {
	pools := make(map[string][]*company)
	for i := range companies {
		comp := &companies[i]
		name := comp.ATS
		if namer, ok := p.sources[comp.ATS].(source.PoolNamer); ok {
			name = namer.PoolName(comp.Slug)
		}
		pools[name] = append(pools[name], comp)
	}
	return pools
}

// fetch gets one company's jobs from its ATS. Every error here is the
// company's problem (unknown ATS, wrong slug, rate limit, timeout...).
func (p *Poller) fetch(ctx context.Context, comp *company) ([]source.Job, error) {
	src, ok := p.sources[comp.ATS]
	if !ok {
		return nil, fmt.Errorf("fetch company %d: no source for ats %q", comp.ID, comp.ATS)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, p.fetchTimeoutOf(src))
	defer cancel()
	jobs, err := src.Fetch(fetchCtx, comp.Slug)
	if err != nil {
		// err already names the ATS and slug, e.g.
		// "greenhouse stripe: status 404: board not found"
		return nil, fmt.Errorf("fetch company %d: %w", comp.ID, err)
	}
	return jobs, nil
}

// maxLastErrorRunes is how many characters of an error companies.last_error
// keeps.
const maxLastErrorRunes = 500

// lastErrorText is what companies.last_error keeps of an error from fetch:
// the text without the board in front, which every reader of the column
// shows anyway, cut to maxLastErrorRunes. A site may have written a part of
// it, so control and format characters (a line break, a terminal escape
// code) become spaces.
//
//	"fetch company 12: personio acme: status 404: board not found" → "status 404: board not found"
func lastErrorText(comp *company, fetchErr error) string {
	text := strings.TrimPrefix(fetchErr.Error(), fmt.Sprintf("fetch company %d: ", comp.ID))
	text = strings.TrimPrefix(text, fmt.Sprintf("%s %s: ", comp.ATS, comp.Slug))
	text = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return ' '
		}
		return r
	}, text)
	return util.Truncate(text, maxLastErrorRunes)
}

// fetchTimeoutOf returns the deadline for one fetch from src: the source's
// own when it names one (source.SlowSource, e.g. Workday reads a board 20
// jobs at a time), else the poll's fetch timeout.
func (p *Poller) fetchTimeoutOf(src source.Source) time.Duration {
	if slowSource, ok := src.(source.SlowSource); ok {
		return slowSource.FetchTimeout()
	}
	return p.cfg.FetchTimeout
}

// process polls one company. A failed fetch is the company's problem: it is
// logged and counted with markFailure, and process returns nil. A rate-limited
// fetch (429) is logged and only recorded with markPolled. The returned error
// is always a database error (save or a mark* call failed), which is the
// whole run's problem, not this company's. The outcome is counted in st; a
// good fetch of a company that was switched off meanwhile is only logged.
func (p *Poller) process(ctx context.Context, comp *company, st *runStats) error {
	jobs, err := p.fetch(ctx, comp)
	if errors.Is(err, source.ErrRateLimited) {
		// Not the company's fault: don't count it (see docs/todo.md, 429s).
		log.Printf("poll: rate limited: %v", err)
		st.rateLimited++
		return markPolled(ctx, p.db, comp.ID, p.now, lastErrorText(comp, err))
	}
	if err != nil {
		log.Printf("poll: %v", err)
		st.failed++
		return markFailure(ctx, p.db, comp.ID, p.now, lastErrorText(comp, err))
	}

	counts, err := saveFetch(ctx, p.db, comp.ID, jobs, p.now)
	if errors.Is(err, errSwitchedOff) {
		log.Printf("poll: company %d %s/%s was switched off during its fetch: nothing saved", comp.ID, comp.ATS, comp.Slug)
		return nil
	}
	if err != nil {
		st.failed++
		// err already names the company id, e.g.
		// "commit tx for company 3: database is locked"
		saveErr := fmt.Errorf("save %s/%s: %w", comp.ATS, comp.Slug, err)
		return errors.Join(saveErr, clearLastError(ctx, p.db, comp.ID))
	}
	st.ok++
	st.jobs += len(jobs)
	st.newJobs += counts.new
	st.changedJobs += counts.changed
	return nil
}

// handle processes companies from queue until it is closed, and returns
// this worker's database errors and counts.
//
// The worker's pacer spaces all its requests by RequestDelay: the clients
// pause inside a board, and handle pauses between two boards, before the
// next board's fetch deadline starts (fetch).
func (p *Poller) handle(ctx context.Context, queue <-chan *company) ([]error, runStats) {
	var errs []error
	var st runStats
	pacer := source.NewRequestPacer(p.cfg.RequestDelay)
	ctx = source.WithRequestPacer(ctx, pacer)
	for q := range queue {
		pacer.Pause(ctx) // none before the worker's first board; a cancelled run ends it at once
		if err := p.process(ctx, q, &st); err != nil {
			errs = append(errs, err)
		}
	}
	return errs, st
}
