package discover

import (
	"context"
	"database/sql"
	"log"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// moveSupportedCandidates is the first step of a run (issue #104): an
// unsupported board that has a client in sources by now gets its ats and slug
// and the status new, so this run can vet it. It sends no request. One whose
// board is a candidate or a company already stays unsupported. The log says how
// many moved and how many stayed for that reason.
func moveSupportedCandidates(ctx context.Context, db *sql.DB, sources map[string]source.Source) error {
	unsupported, err := store.LoadUnsupportedCandidates(ctx, db)
	if err != nil {
		return err
	}
	moved, stayed := 0, 0
	for _, candidate := range unsupported {
		ats, slug, isBoard := board.ReadUnsupported(sources, candidate.ATS, candidate.Slug)
		if !isBoard {
			continue
		}
		isMoved, err := store.UpdateUnsupportedCandidate(ctx, db, candidate.ID, ats, slug, store.CandidateNew)
		if err != nil {
			return err
		}
		if isMoved {
			moved++
		} else {
			stayed++
		}
	}
	if moved > 0 || stayed > 0 {
		log.Printf("discover: %d unsupported boards have a client now and are new; %d stay, because their board is a candidate or a company already", moved, stayed)
	}
	return nil
}
