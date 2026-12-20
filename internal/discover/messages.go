package discover

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// Messenger tells the owner about boards. The Telegram sender is the real one;
// tests use a fake. An error that wraps match.ErrNotifySystemic means that the
// next message would fail too.
type Messenger interface {
	// SendAddReport tells which boards were added and why others wait.
	SendAddReport(ctx context.Context, report AddReport) error
	// SendQuestion asks whether the board of candidate should be added.
	SendQuestion(ctx context.Context, candidate store.Candidate) error
}

// sendMessages is the last step of a run (issue #102): one message about the
// boards added, if any, then a question per board that a vet left to the owner.
// A message that fails is only logged: a question is asked again in the next
// run, the message about the added boards is not repeated. So an error is always
// about the database.
func sendMessages(ctx context.Context, db *sql.DB, cfg Config, report AddReport, now time.Time) error {
	if cfg.Messenger == nil {
		log.Print("discover: no messages are sent: Telegram is not set up")
		return nil
	}
	if len(report.Added) > 0 {
		if err := cfg.Messenger.SendAddReport(ctx, report); err != nil {
			log.Printf("discover: the message about the %d added boards was not sent: %v", len(report.Added), err)
			if errors.Is(err, match.ErrNotifySystemic) {
				return nil
			}
		}
	}

	toAsk, err := store.LoadCandidatesToAsk(ctx, db, cfg.MaxAsksPerRun)
	if err != nil {
		return err
	}
	for _, candidate := range toAsk {
		if ctx.Err() != nil {
			return nil // the run was stopped
		}
		if err := cfg.Messenger.SendQuestion(ctx, candidate); err != nil {
			log.Printf("discover: %s %q: the question was not sent: %v", candidate.ATS, candidate.Slug, err)
			if errors.Is(err, match.ErrNotifySystemic) {
				return nil
			}
			continue
		}
		// WithoutCancel: the question is out, so a stop must not make it come twice.
		if err := store.MarkCandidateAsked(context.WithoutCancel(ctx), db, candidate.ID, now); err != nil {
			return err
		}
		log.Printf("discover: %s %q: the owner is asked, passes=%d", candidate.ATS, candidate.Slug, candidate.Passes)
	}
	return nil
}
