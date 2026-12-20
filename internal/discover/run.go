// Package discover finds job boards for the company list. A run (issue #100)
// vets the boards that wait as candidates, slowly and never during a poll, adds
// approved ones (#101) and tells the owner (#102):
//
//	boards without a client that have one now ──▶ new candidates (#104)
//	        │
//	candidates that are due, oldest first
//	        │
//	one worker per ATS ──▶ match.VetCandidate ──▶ the result is saved
//	        │
//	approved boards, most passes first ──▶ a few per day become companies
//	        │
//	messages to the owner: the boards added, a question per board with few passes
//	        │
//	Summary
//
// The rules and their tests are in run_test.go, add_test.go, messages_test.go
// and unsupported_test.go.
package discover

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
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
	DefaultMaxAddsPerDay   = 15
	DefaultMaxBacklog      = 500
	DefaultMaxAsksPerRun   = 10
)

// Config is what a run needs.
type Config struct {
	Vet             match.VetConfig
	RequestDelay    time.Duration // a worker's pause before each request but its first; 0 = none
	RequestJitter   time.Duration // longest random part on top of RequestDelay; 0 = none
	MaxBoardsPerRun int           // 0 = none
	PollLock        string        // the file that is locked while a poll runs; "" = do not look
	PollWait        time.Duration // look at a held PollLock again after this time; must be > 0
	NoAdd           bool          // add no board to the company list; questions are still sent
	MaxAddsPerDay   int           // boards added per calendar day in UTC; 0 = none
	MaxBacklog      int           // add no board while more jobs than this wait (match.CountBacklog)
	Messenger       Messenger     // tells the owner about boards; nil = not set up: the run logs one line and sends nothing
	MaxAsksPerRun   int           // most questions in one run; 0 = none
}

// Summary counts what one run did.
type Summary struct {
	Vetted       int // boards with a saved result, the sum of the next four
	Approved     int
	Ask          int
	NoMatch      int
	Incomplete   int
	StoppedHosts int // hosts that answered 429
	Added        int // boards this run added to the company list, also ones approved earlier
	Waiting      int // approved boards that are no companies yet; 0 when a stop or an error came before their count
}

// String is the summary line of a run.
func (s Summary) String() string {
	return fmt.Sprintf("discover: vetted=%d approved=%d ask=%d no_match=%d incomplete=%d stopped_hosts=%d added=%d waiting=%d",
		s.Vetted, s.Approved, s.Ask, s.NoMatch, s.Incomplete, s.StoppedHosts, s.Added, s.Waiting)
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

// Run moves the unsupported boards that have a client now to the new ones
// (moveSupportedCandidates), vets the candidates that are due at now, the time
// of the run, then adds approved boards to the company list (addApprovedBoards)
// and tells the owner (sendMessages). The Summary is right also beside an error,
// which is always about the database or the poll lock, never about a board or a
// message. A cancelled ctx ends the run early and is no error: a board whose vet
// was cut off keeps its old row, no further board is added and no message is sent.
//
// It works in rounds. A board that is left out because its host answered 429
// does not count for MaxBoardsPerRun: the next round takes another one instead.
// Else a long list of boards on one such host would keep all others waiting.
func Run(ctx context.Context, db *sql.DB, cfg Config, now time.Time) (Summary, error) {
	startedAt := time.Now() // not now, which is a made-up time in a test

	var gate source.RequestGate // nil = always open
	if cfg.PollLock != "" {
		lock := &pollLock{path: cfg.PollLock, wait: cfg.PollWait}
		if err := lock.check(); err != nil {
			return Summary{}, err
		}
		gate = lock
	}
	if err := moveSupportedCandidates(ctx, db, cfg.Vet.Sources); err != nil && ctx.Err() == nil {
		return Summary{}, err
	}
	due, err := store.LoadDueCandidates(ctx, db, now)
	if ctx.Err() != nil {
		return Summary{}, nil // stopped before the first board
	}
	if err != nil {
		return Summary{}, err
	}

	workers := map[string]*atsWorker{} // by ATS
	boardsLeft := cfg.MaxBoardsPerRun
	for ctx.Err() == nil {
		// 1. The oldest boards that may still be asked, up to the cap.
		due = slices.DeleteFunc(due, func(candidate store.Candidate) bool {
			worker := workers[candidate.ATS]
			return worker != nil && !worker.mayAsk(candidate)
		})
		round := due[:min(len(due), boardsLeft)]
		due = due[len(round):]
		if len(round) == 0 {
			break
		}

		// 2. One worker per ATS vets its part of them. It lives for the whole
		// run, so its pause also comes between two rounds.
		var wg sync.WaitGroup
		for ats, queue := range groupByATS(round) {
			if workers[ats] == nil {
				workers[ats] = &atsWorker{
					db: db, cfg: cfg.Vet, now: now, client: cfg.Vet.Sources[ats], stoppedHosts: map[string]bool{},
					pacer: source.NewSlowRequestPacer(cfg.RequestDelay, cfg.RequestJitter, gate),
				}
			}
			worker := workers[ats]
			wg.Go(func() { worker.vetQueue(ctx, queue) })
		}
		wg.Wait()

		boardsLeft = cfg.MaxBoardsPerRun
		for _, worker := range workers {
			boardsLeft -= worker.boardsAsked
		}
	}

	var summary Summary
	var errs []error
	rateLimitedATS := map[string]bool{}
	for ats, worker := range workers {
		summary.add(worker.summary)
		errs = append(errs, worker.err)
		rateLimitedATS[ats] = len(worker.stoppedHosts) > 0
	}
	if ctx.Err() == nil {
		report, addErr := addApprovedBoards(ctx, db, cfg, rateLimitedATS, now.Add(time.Since(startedAt)))
		summary.Added, summary.Waiting = len(report.Added), report.Waiting
		messagesErr := sendMessages(ctx, db, cfg, report, now.Add(time.Since(startedAt)))
		if ctx.Err() == nil { // else it is the stop, no error
			errs = append(errs, addErr, messagesErr)
		}
	}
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

// atsWorker vets the boards of one ATS, one after the other.
type atsWorker struct {
	db           *sql.DB
	cfg          match.VetConfig
	now          time.Time
	client       source.Source // of its ATS
	pacer        *source.RequestPacer
	stoppedHosts map[string]bool // they answered 429 (see hostOf)
	boardsAsked  int             // also those without a saved result
	summary      Summary         // of all its boards so far
	err          error           // the database error that stopped it
}

// mayAsk reports whether the board of candidate may get requests.
func (w *atsWorker) mayAsk(candidate store.Candidate) bool {
	return w.err == nil && !w.stoppedHosts[w.hostOf(candidate)]
}

// vetQueue vets the candidates in queue. One whose host answered 429 is left
// out and stays due. The worker stops at the first database error, because no
// result could be saved.
func (w *atsWorker) vetQueue(ctx context.Context, queue []store.Candidate) {
	ctx = source.WithRequestPacer(ctx, w.pacer)
	for _, candidate := range queue {
		if !w.mayAsk(candidate) {
			continue
		}
		w.boardsAsked++
		result, status, err := match.VetCandidate(ctx, w.db, candidate, w.cfg, w.now)
		if ctx.Err() != nil && err != nil {
			return // the run was stopped
		}
		if errors.Is(err, store.ErrCandidateRefused) {
			log.Printf("discover: %v", err) // its status changed during the vet
			continue
		}
		if err != nil {
			w.err = err
			return
		}

		w.summary.countVet(status)
		log.Printf("discover: %s %q: %s passes=%d jobs_seen=%d jds_read=%d error=%q",
			candidate.ATS, candidate.Slug, status, result.Passes, result.JobsSeen, result.JDsRead, result.Error)
		if result.IsRateLimited {
			host := w.hostOf(candidate)
			w.stoppedHosts[host] = true
			w.summary.StoppedHosts++
			log.Printf("discover: no more requests to %q in this run: it answered 429", host)
		}
	}
}

// hostOf names what a 429 of the candidate's board stops: the board's own host
// (source.HostPerBoard: Workday), its site (source.PoolNamer: JSON-LD), or the
// one host of the whole ATS, named by the ATS.
func (w *atsWorker) hostOf(candidate store.Candidate) string {
	switch client := w.client.(type) {
	case source.HostPerBoard:
		return cmp.Or(client.BoardHost(candidate.Slug), candidate.ATS)
	case source.PoolNamer:
		return client.PoolName(candidate.Slug)
	}
	return candidate.ATS
}
