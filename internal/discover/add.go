package discover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// addApprovedBoards is the last step of a run (issue #101): it adds approved
// boards to the company list, slowly, because every new board costs requests
// at each poll, and its jobs cost detail requests and scoring calls.
//
//	approved, most passes first, then oldest
//	   ├─ a 429 stopped a host of its ATS in this run ──▶ waits
//	   ├─ MaxAddsPerDay added today (UTC) ──────────────▶ it and the rest wait
//	   ├─ more than MaxBacklog jobs wait ───────────────▶ it and the rest wait
//	   └─ else ─────────────────────────────────────────▶ added
//
// rateLimitedATS are the ATSs with a stopped host. now is the time of this
// step, not of the start of the run: it decides which day a board counts for.
// An error is always about the database. waiting is 0 when the approved boards
// could not be loaded. The log says why boards wait.
func addApprovedBoards(ctx context.Context, db *sql.DB, cfg Config, rateLimitedATS map[string]bool, now time.Time) (added, waiting int, err error) {
	if !cfg.NoAdd {
		if err := linkApprovedCompanies(ctx, db, now); err != nil {
			return 0, 0, err
		}
	}
	approved, err := store.LoadApprovedCandidates(ctx, db)
	if err != nil {
		return 0, 0, err
	}
	waiting = len(approved)
	if cfg.NoAdd {
		logWaiting(waiting, "-no-add")
		return 0, waiting, nil
	}
	addedToday, err := store.CountAddedOnDay(ctx, db, now)
	if err != nil {
		return 0, waiting, err
	}
	backlog, err := match.CountBacklog(ctx, db)
	if err != nil {
		return 0, waiting, err
	}

	approved = leaveOutRateLimited(approved, rateLimitedATS)
	refused := 0
	for i, candidate := range approved {
		if addedToday+added >= cfg.MaxAddsPerDay {
			logWaiting(len(approved)-i, fmt.Sprintf("%d added today", addedToday+added))
			break
		}
		if backlog > cfg.MaxBacklog {
			logWaiting(len(approved)-i, fmt.Sprintf("backlog of %d jobs", backlog))
			break
		}
		companyID, err := addBoard(ctx, db, cfg, candidate, now)
		switch {
		case err == nil:
			added++
			waiting--
			log.Printf("discover: %s %q: added as company %d, passes=%d", candidate.ATS, candidate.Slug, companyID, candidate.Passes)
		case errors.Is(err, store.ErrCompanyExists), errors.Is(err, store.ErrCandidateRefused):
			waiting-- // since the load, the owner added it by hand or skipped it
			log.Printf("discover: %s %q is passed over: %v", candidate.ATS, candidate.Slug, err)
		case errors.Is(err, errBadSlug), errors.Is(err, store.ErrUnknownATS):
			refused++
			log.Printf("discover: %s %q cannot be added: %v", candidate.ATS, candidate.Slug, err)
		default:
			return added, waiting, err
		}
	}
	logWaiting(refused, "they cannot be added, see above")
	return added, waiting, nil
}

// linkApprovedCompanies closes the approved boards that are in the company list
// already, and logs how many.
func linkApprovedCompanies(ctx context.Context, db *sql.DB, now time.Time) error {
	linked, err := store.LinkApprovedCompanies(ctx, db, now)
	if linked > 0 {
		log.Printf("discover: %d approved boards were in the company list already", linked)
	}
	return err
}

// leaveOutRateLimited returns the boards of the other ATSs, in the same order,
// and logs how many boards of rateLimitedATS wait.
func leaveOutRateLimited(approved []store.Candidate, rateLimitedATS map[string]bool) []store.Candidate {
	var mayBeAdded []store.Candidate
	waitingByATS := map[string]int{}
	for _, candidate := range approved {
		if rateLimitedATS[candidate.ATS] {
			waitingByATS[candidate.ATS]++
			continue
		}
		mayBeAdded = append(mayBeAdded, candidate)
	}
	for _, ats := range slices.Sorted(maps.Keys(waitingByATS)) {
		logWaiting(waitingByATS[ats], ats+" answered 429 in this run")
	}
	return mayBeAdded
}

// errBadSlug means the client of the board's ATS refuses the slug.
var errBadSlug = errors.New("bad slug")

// addBoard adds one board as `gogetjob company add` does.
func addBoard(ctx context.Context, db *sql.DB, cfg Config, candidate store.Candidate, now time.Time) (companyID int64, err error) {
	if err := board.CheckSlug(cfg.Vet.Sources, candidate.ATS, candidate.Slug); err != nil {
		return 0, fmt.Errorf("%w: %w", errBadSlug, err)
	}
	return store.AddApprovedCandidate(ctx, db, candidate, now)
}

// logWaiting says why boards wait; without boards it says nothing.
func logWaiting(boards int, reason string) {
	if boards > 0 {
		log.Printf("discover: %d approved boards wait: %s", boards, reason)
	}
}
