// Package poller fetches ATS job postings concurrently and saves the results in the DB.
package poller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"gogetjob/internal/source"
)

// markSuccess records a successful poll: the company was polled and fetched
// at now, and its failure streak is reset.
func markSuccess(ctx context.Context, db execer, companyID int64, now string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies
		SET last_polled_at = ?, last_success_at = ?, consecutive_failures = 0
		WHERE id = ?`,
		now, now, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d polled ok: %w", companyID, err)
	}
	return nil
}

// markFailure records a failed poll: the company was polled at now, the
// failure streak grows by one, and last_success_at is left as it was.
func markFailure(ctx context.Context, db execer, companyID int64, now string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies
		SET last_polled_at = ?, consecutive_failures = consecutive_failures + 1
		WHERE id = ?`,
		now, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d poll failed: %w", companyID, err)
	}
	return nil
}

// markPolled records a poll that was neither a success nor the company's
// fault (rate limited): only last_polled_at changes, the failure streak and
// last_success_at are left as they were.
func markPolled(ctx context.Context, db execer, companyID int64, now string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE companies SET last_polled_at = ? WHERE id = ?`,
		now, companyID,
	)
	if err != nil {
		return fmt.Errorf("mark company %d polled: %w", companyID, err)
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
	Workers      int              // companies fetched at the same time
	FetchTimeout time.Duration    // deadline for one company's fetch (a source.SlowSource names its own)
	Now          func() time.Time // clock; nil means time.Now
}

// Defaults for Config fields left empty.
const (
	DefaultWorkers      = 3               // companies fetched at the same time
	DefaultFetchTimeout = 8 * time.Second // deadline for one company's fetch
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
	if cfg.Workers < 1 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.FetchTimeout <= 0 {
		cfg.FetchTimeout = DefaultFetchTimeout // 0 would expire every fetch at once
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Poller{db: db, sources: sources, cfg: cfg}
}

// Run polls every active company once; returns only DB errors.
func (p *Poller) Run(ctx context.Context) error {
	// load companies from the database
	companies, err := loadCompanies(ctx, p.db)
	if err != nil {
		return err
	}

	// one time for the whole run
	p.now = p.cfg.Now().UTC().Format(time.RFC3339)

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex // guards errs and stats: several workers add to them
		errs  []error
		stats runStats
	)
	companyChan := make(chan *company)

	// start handlers, before sending, so wg counts them before Wait
	for i := 0; i < p.cfg.Workers; i++ {
		wg.Go(func() {
			workerErrs, workerStats := p.handle(ctx, companyChan)
			mu.Lock()
			errs = append(errs, workerErrs...)
			stats.add(workerStats)
			mu.Unlock()
		})
	}

	// send tasks to channels
	for i := range companies {
		companyChan <- &companies[i]
	}
	close(companyChan)
	wg.Wait()

	// After Wait every worker is done, so stats can be read without the lock.
	log.Printf("poll: %d companies: %d ok, %d failed, %d rate limited, %d jobs fetched, %d new, %d changed",
		len(companies), stats.ok, stats.failed, stats.rateLimited, stats.jobs, stats.newJobs, stats.changedJobs)
	return errors.Join(errs...) // nil when there were no errors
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

// fetch gets one company's jobs from its ATS. Every error here is the
// company's problem (unknown ATS, wrong slug, rate limit, timeout...).
func (p *Poller) fetch(ctx context.Context, comp *company) ([]source.Job, error) {
	src, ok := p.sources[comp.ATS]
	if !ok {
		return nil, fmt.Errorf("company %d: no source for ats %q", comp.ID, comp.ATS)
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
// whole run's problem, not this company's. The outcome is counted in st.
func (p *Poller) process(ctx context.Context, comp *company, st *runStats) error {
	jobs, err := p.fetch(ctx, comp)
	if errors.Is(err, source.ErrRateLimited) {
		// Not the company's fault: don't count it (see docs/todo.md, 429s).
		log.Printf("poll: rate limited: %v", err)
		st.rateLimited++
		return markPolled(ctx, p.db, comp.ID, p.now)
	}
	if err != nil {
		log.Printf("poll: %v", err)
		st.failed++
		return markFailure(ctx, p.db, comp.ID, p.now)
	}

	counts, err := saveFetch(ctx, p.db, comp.ID, jobs, p.now)
	if err != nil {
		st.failed++
		// err already names the company id, e.g.
		// "commit tx for company 3: database is locked"
		return fmt.Errorf("save %s/%s: %w", comp.ATS, comp.Slug, err)
	}
	st.ok++
	st.jobs += len(jobs)
	st.newJobs += counts.new
	st.changedJobs += counts.changed
	return nil
}

// handle processes companies from queue until it is closed, and returns
// this worker's database errors and counts.
func (p *Poller) handle(ctx context.Context, queue <-chan *company) ([]error, runStats) {
	var errs []error
	var st runStats
	for q := range queue {
		if err := p.process(ctx, q, &st); err != nil {
			errs = append(errs, err)
		}
	}
	return errs, st
}
