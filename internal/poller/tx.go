package poller

import (
	"context"
	"database/sql"
	"fmt"

	"gogetjob/internal/source"
)

// execer is anything that can run a SQL statement. Both *sql.DB and
// *sql.Tx have this method, so upsert, delist and markSuccess/markFailure
// accept either:
// a plain DB (each statement on its own) or a transaction (all together).
// The ctx lets a cancelled or timed-out run stop a statement mid-way.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// saveFetch stores one company's successful fetch in a single transaction:
// upsert its jobs, delist the ones not seen this run, mark the company as
// polled successfully. If any step fails, Rollback undoes all of them, so
// the DB never holds a half-saved company.
//
// If ctx is cancelled before Commit, the transaction is rolled back.
func saveFetch(ctx context.Context, db *sql.DB, companyID int64, jobs []source.Job, now string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx for company %d: %w", companyID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	if err := upsert(ctx, tx, companyID, jobs, now); err != nil {
		return err
	}
	if err := delist(ctx, tx, companyID, now); err != nil {
		return err
	}
	if err := markSuccess(ctx, tx, companyID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx for company %d: %w", companyID, err)
	}
	return nil
}
