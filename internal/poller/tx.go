package poller

import (
	"context"
	"database/sql"
	"fmt"

	"gogetjob/internal/source"
)

// execer is anything that can run a SQL statement (ExecContext) or run one
// and read one row back (QueryRowContext, e.g. for RETURNING). Both *sql.DB
// and *sql.Tx have these methods, so upsert, delist and
// markSuccess/markFailure accept either:
// a plain DB (each statement on its own) or a transaction (all together).
// The ctx lets a cancelled or timed-out run stop a statement mid-way.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// saveFetch stores one company's successful fetch in a single transaction:
// upsert its jobs, delist the ones not seen this run, mark the company as
// polled successfully. If any step fails, Rollback undoes all of them, so
// the DB never holds a half-saved company. It returns upsert's counts of
// new and changed jobs.
//
// A company that was switched off since its fetch started is not saved
// either (errSwitchedOff): its jobs would be listed again, and no later poll
// would read the board to delist them. The check comes last, but nothing can
// switch the company off in between: the first write holds the database's
// only write lock until the Commit.
//
// If ctx is cancelled before Commit, the transaction is rolled back.
func saveFetch(ctx context.Context, db *sql.DB, companyID int64, jobs []source.Job, now string) (upsertCounts, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return upsertCounts{}, fmt.Errorf("begin tx for company %d: %w", companyID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	counts, err := upsert(ctx, tx, companyID, jobs, now)
	if err != nil {
		return upsertCounts{}, err
	}
	if err := delist(ctx, tx, companyID, now); err != nil {
		return upsertCounts{}, err
	}
	if err := markSuccess(ctx, tx, companyID, now); err != nil {
		return upsertCounts{}, err
	}
	if err := tx.Commit(); err != nil {
		return upsertCounts{}, fmt.Errorf("commit tx for company %d: %w", companyID, err)
	}
	return counts, nil
}
