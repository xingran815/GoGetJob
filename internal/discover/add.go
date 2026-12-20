package discover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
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
// added and waiting are right also beside an error, which is always about the
// database. The log says why boards wait.
func addApprovedBoards(ctx context.Context, db *sql.DB, cfg Config, rateLimitedATS map[string]bool, now time.Time) (added, waiting int, err error) {
	if !cfg.NoAdd {
		linked, err := store.LinkApprovedCompanies(ctx, db, now)
		if err != nil {
			return 0, 0, err
		}
		if linked > 0 {
			log.Printf("discover: %d approved boards were in the company list already", linked)
		}
	}
	approved, err := store.LoadApprovedCandidates(ctx, db)
	if err != nil {
		return 0, 0, err
	}
	if cfg.NoAdd {
		logWaiting(len(approved), "-no-add")
		return 0, len(approved), nil
	}
	addedToday, err := store.CountAddedOnDay(ctx, db, now)
	if err != nil {
		return 0, len(approved), err
	}
	backlog, err := match.CountBacklog(ctx, db)
	if err != nil {
		return 0, len(approved), err
	}

	waitingByATS := map[string]int{} // boards left out after a 429
	refused := 0
	for i, candidate := range approved {
		if rateLimitedATS[candidate.ATS] {
			waitingByATS[candidate.ATS]++
			continue
		}
		if addedToday+added >= cfg.MaxAddsPerDay {
			logWaiting(len(approved)-i, fmt.Sprintf("%d added today", addedToday+added))
			break
		}
		if backlog > cfg.MaxBacklog {
			logWaiting(len(approved)-i, fmt.Sprintf("backlog of %d jobs", backlog))
			break
		}
		companyID, err := addBoard(ctx, db, cfg, candidate, now)
		if isAboutTheBoard(err) {
			log.Printf("discover: %s %q is not added: %v", candidate.ATS, candidate.Slug, err)
			refused++
			continue
		}
		if err != nil {
			return added, len(approved) - added, err
		}
		added++
		log.Printf("discover: %s %q: added as company %d, passes=%d", candidate.ATS, candidate.Slug, companyID, candidate.Passes)
	}
	for ats, boards := range waitingByATS {
		logWaiting(boards, ats+" answered 429 in this run")
	}
	logWaiting(refused, "they cannot be added, see above")
	return added, len(approved) - added, nil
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

// isAboutTheBoard reports whether err of addBoard says that this one board
// cannot be added. The next one still can, unlike after a database error.
func isAboutTheBoard(err error) bool {
	return errors.Is(err, errBadSlug) ||
		errors.Is(err, store.ErrUnknownATS) ||
		errors.Is(err, store.ErrCompanyExists) || // added by hand since the load: the next run links it
		errors.Is(err, store.ErrCandidateRefused) // the owner skipped it since the load
}

// logWaiting says why boards wait; without boards it says nothing.
func logWaiting(boards int, reason string) {
	if boards > 0 {
		log.Printf("discover: %d approved boards wait: %s", boards, reason)
	}
}
