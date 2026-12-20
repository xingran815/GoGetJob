// Package discover finds job boards for the company list. A run (issue #100)
// vets the boards that wait as candidates, slowly and never during a poll:
//
//	candidates that are due, oldest first
//	        │
//	one worker per ATS ──▶ match.VetCandidate ──▶ the result is saved
//	        │
//	Summary
//
// The rules and their tests are in run_test.go.
package discover

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// The settings of a run when the config file does not set them (the block
// `discover`, explained in config.yaml).
const (
	DefaultRequestDelay    = 5 * time.Second
	DefaultRequestJitter   = 2 * time.Second
	DefaultMaxBoardsPerRun = 500
	DefaultPollWait        = 30 * time.Second
)

// Config is what a run needs.
type Config struct {
	Vet             match.VetConfig
	RequestDelay    time.Duration // a worker's pause before each request but its first; 0 = none
	RequestJitter   time.Duration // longest random part on top of RequestDelay; 0 = none
	MaxBoardsPerRun int           // 0 = none
	PollLock        string        // the file that is locked while a poll runs; "" = do not look
	PollWait        time.Duration // look at a held PollLock again after this time; must be > 0
}

// Summary counts what one run did.
type Summary struct {
	Vetted       int // boards with a saved result, the sum of the next four
	Approved     int
	Ask          int
	NoMatch      int
	Incomplete   int
	StoppedHosts int // hosts that answered 429
}

// String is the summary line of a run.
func (s Summary) String() string {
	return fmt.Sprintf("discover: vetted=%d approved=%d ask=%d no_match=%d incomplete=%d stopped_hosts=%d",
		s.Vetted, s.Approved, s.Ask, s.NoMatch, s.Incomplete, s.StoppedHosts)
}

// countVet counts one saved result.
func (s *Summary) countVet(status store.CandidateStatus) {
	s.Vetted++
	switch status {
	case store.CandidateApproved:
		s.Approved++
	case store.CandidateAsk:
		s.Ask++
	case store.CandidateNoMatch:
		s.NoMatch++
	case store.CandidateIncomplete:
		s.Incomplete++
	}
}

// add adds the counts of one worker.
func (s *Summary) add(worker Summary) {
	s.Vetted += worker.Vetted
	s.Approved += worker.Approved
	s.Ask += worker.Ask
	s.NoMatch += worker.NoMatch
	s.Incomplete += worker.Incomplete
	s.StoppedHosts += worker.StoppedHosts
}

// Run vets the candidates that are due at now, the time of the run. The
// Summary is right also beside an error, which is always about the database or
// the poll lock, never about a board. A cancelled ctx ends the run early and is
// no error: a board whose vet was cut off keeps its old row.
func Run(ctx context.Context, db *sql.DB, cfg Config, now time.Time) (Summary, error) {
	var gate source.RequestGate // nil = always open
	if cfg.PollLock != "" {
		lock := &pollLock{path: cfg.PollLock, wait: cfg.PollWait}
		if err := lock.check(); err != nil {
			return Summary{}, err
		}
		gate = lock
	}
	due, err := store.LoadDueCandidates(ctx, db, now)
	if ctx.Err() != nil {
		return Summary{}, nil // stopped before the first board
	}
	if err != nil {
		return Summary{}, err
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex // guards summary and errs
		summary Summary
		errs    []error
	)
	for _, queue := range groupByATS(due[:min(len(due), cfg.MaxBoardsPerRun)]) {
		pacer := source.NewSlowRequestPacer(cfg.RequestDelay, cfg.RequestJitter, gate)
		wg.Go(func() {
			workerSummary, err := vetQueue(source.WithRequestPacer(ctx, pacer), db, queue, cfg.Vet, now)
			mu.Lock()
			defer mu.Unlock()
			summary.add(workerSummary)
			errs = append(errs, err)
		})
	}
	wg.Wait()
	return summary, errors.Join(errs...) // nil when all are nil
}

// groupByATS returns one queue per ATS, each in the order given. All JSON-LD
// sites are one queue, unlike in the poll: a list can name hundreds of sites,
// and each would get a worker.
func groupByATS(candidates []store.Candidate) map[string][]store.Candidate {
	queues := map[string][]store.Candidate{}
	for _, candidate := range candidates {
		queues[candidate.ATS] = append(queues[candidate.ATS], candidate)
	}
	return queues
}

// vetQueue is one worker: it vets the candidates of one ATS one after the
// other. A host that answered 429 gets no more requests; its boards stay due.
// It stops at the first database error, because no result could be saved.
func vetQueue(ctx context.Context, db *sql.DB, queue []store.Candidate, cfg match.VetConfig, now time.Time) (Summary, error) {
	var summary Summary
	stoppedHosts := map[string]bool{}
	for _, candidate := range queue {
		host := hostOf(cfg.Sources[candidate.ATS], candidate)
		if stoppedHosts[host] {
			continue
		}
		result, status, err := match.VetCandidate(ctx, db, candidate, cfg, now)
		if ctx.Err() != nil && err != nil {
			return summary, nil // the run was stopped
		}
		if errors.Is(err, store.ErrCandidateRefused) {
			log.Printf("discover: %v", err) // its status changed during the vet
			continue
		}
		if err != nil {
			return summary, err
		}

		summary.countVet(status)
		log.Printf("discover: %s %q: %s passes=%d jobs_seen=%d jds_read=%d error=%q",
			candidate.ATS, candidate.Slug, status, result.Passes, result.JobsSeen, result.JDsRead, result.Error)
		if result.IsRateLimited {
			stoppedHosts[host] = true
			summary.StoppedHosts++
			log.Printf("discover: no more requests to %q in this run: it answered 429", host)
		}
	}
	return summary, nil
}

// hostOf names what a 429 of the candidate's board stops: the board's own host
// (source.HostPerBoard: Workday), its site (source.PoolNamer: JSON-LD), or the
// one host of the whole ATS, named by the ATS.
func hostOf(client source.Source, candidate store.Candidate) string {
	switch client := client.(type) {
	case source.HostPerBoard:
		return cmp.Or(client.BoardHost(candidate.Slug), candidate.ATS)
	case source.PoolNamer:
		return client.PoolName(candidate.Slug)
	}
	return candidate.ATS
}
