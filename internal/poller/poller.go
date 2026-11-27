package poller

import (
	"context"
	"database/sql"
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

type Company struct {
	Slug string
	ATS  string
	ID   int64
}

type Config struct {
	fATS map[string]source.Source
	DB   *sql.DB
	Now  string
}

const MaxOutstanding = 3

func NewConfig(mapATS map[string]source.Source, db *sql.DB, now string) Config {
	return Config{
		fATS: mapATS,
		DB:   db,
		Now:  now,
	}
}

func Poller(ctx context.Context, db *sql.DB, mapATS map[string]source.Source) {
	// load companies from the database
	companies, err := loadCompanies(ctx, db)
	if err != nil {
		// TODO: return err once Run returns an error (decision 1)
		log.Printf("poll: %v", err)
		return
	}

	// initialize config
	cfg := NewConfig(mapATS, db, time.Now().UTC().Format(time.RFC3339))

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

// loadCompanies returns every active company, in id order.
func loadCompanies(ctx context.Context, db *sql.DB) ([]Company, error) {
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
	companies := make([]Company, 0, defaultCompanyCap)
	for rows.Next() {
		var c Company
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

func process(ctx context.Context, cfg Config, comp *Company) error {
	src, ok := cfg.fATS[comp.ATS]
	if !ok {
		// err already names the ATS and slug, e.g.
		// "greenhouse stripe: status 404: board not found"
		return fmt.Errorf("cannot find ATS interface ID: %d, ATS: %s",
			comp.ID, comp.ATS)
	}
	jobs, err := src.Fetch(ctx, comp.Slug)
	if err != nil {
		// err already names the ATS and slug, e.g.
		// "greenhouse stripe: status 404: board not found"
		return fmt.Errorf("fetch company %d: %w", comp.ID, err)
	}

	err = saveFetch(ctx, cfg.DB, comp.ID, jobs, cfg.Now)
	if err != nil {
		// err already names the company id, e.g.
		// "commit tx for company 3: database is locked"
		return fmt.Errorf("save %s/%s: %w", comp.ATS, comp.Slug, err)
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
