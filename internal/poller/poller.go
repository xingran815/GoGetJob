package poller

import (
	"context"
	"database/sql"
	"fmt"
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

type Company struct {
	Slug string
	ATS  string
	ID   int64
}

type Config struct {
	fFetch map[string]source.Source
	DB     *sql.DB
	Now    string
}

const MaxOutstanding = 3

func Run(ctx context.Context, db *sql.DB) {
	// load companies from the database
	var companies []Company
	loadCompany(ctx, db, &companies)

	// initialize config
	var cfg Config
	cfg.Now = time.Now().UTC().Format(time.RFC3339)
	cfg.DB = db

	var wg sync.WaitGroup
	companyChan := make(chan *Company, MaxOutstanding)
	Serve(ctx, cfg, companyChan, &wg)

	// send tasks to channels
	for i := range companies {
		companyChan <- &companies[i]
	}
	close(companyChan)
	wg.Wait()
}

func loadCompany(ctx context.Context, db *sql.DB, companies *[]Company) {

}

func process(ctx context.Context, cfg Config, comp *Company) error {
	jobs, err := cfg.fFetch[comp.ATS].Fetch(ctx, comp.Slug)
	if err != nil {
		// TODO: add error msg
		return fmt.Errorf("")
	}
	// check error, if there is any error markFailure
	err = saveFetch(ctx, cfg.DB, comp.ID, jobs, cfg.Now)
	if err != nil {
		// TODO: add error msg
		return fmt.Errorf("")
	}
	return nil
}

func handle(ctx context.Context, cfg Config, queue chan *Company) {
	for q := range queue {
		err := process(ctx, cfg, q)
		if err != nil {
			// I don't thin we should return anything,
			// we need to log the error
			markFailure(ctx, cfg.DB, q.ID, cfg.Now)
		}
	}
}

func Serve(ctx context.Context, cfg Config, clientRequests chan *Company, wg *sync.WaitGroup) {
	// Start handlers
	for i := 0; i < MaxOutstanding; i++ {
		wg.Go(func() {
			handle(ctx, cfg, clientRequests)
		})
	}
}
