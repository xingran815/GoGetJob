package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrUnknownCompany means no company has the given id.
var ErrUnknownCompany = errors.New("unknown company")

// CompanySwitch is the result of DeactivateCompany and ActivateCompany:
// the company as it is after the call, whether the call changed its
// active flag, and how many of its jobs were delisted.
type CompanySwitch struct {
	Company      Company // the company after the switch
	HasChanged   bool    // false: the active flag was already as wanted; DeactivateCompany may still have delisted jobs
	DelistedJobs int64   // jobs DeactivateCompany delisted; ActivateCompany changes no job
}

// DeactivateCompany switches a company off: the poll no longer reads its
// board, and its listed jobs are delisted at now, in one transaction.
// Nothing is deleted. A company that is already off is not an error, and
// its listed jobs are delisted too: a board switched off by hand (before
// this command) left them listed. An unknown id is ErrUnknownCompany.
//
// Why delist: the detail, scoring and notify stages look only at
// jobs.delisted_at. Jobs left listed would still get requests, scoring
// calls and alerts for a board nobody reads.
func DeactivateCompany(ctx context.Context, db *sql.DB, companyID int64, now time.Time) (CompanySwitch, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("deactivate company %d: %w", companyID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	// First the UPDATE, then the read: a transaction that starts with a read
	// fails at its first write when a poll has saved something in between.
	switched, err := changedRows(tx.ExecContext(ctx, `
		UPDATE companies SET active = 0
		WHERE id = ? AND active = 1`, companyID))
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("deactivate company %d: %w", companyID, err)
	}
	// Delist even when the company was off already (switched = 0): a board
	// switched off by hand with SQL left its jobs listed. "delisted_at IS
	// NULL" skips jobs delisted earlier, so they keep their first time.
	delistedJobs, err := changedRows(tx.ExecContext(ctx, `
		UPDATE jobs SET delisted_at = ?
		WHERE company_id = ? AND delisted_at IS NULL`,
		now.UTC().Format(time.RFC3339), companyID))
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("deactivate company %d: delist its jobs: %w", companyID, err)
	}
	company, err := loadCompany(ctx, tx, companyID)
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("deactivate company %d: %w", companyID, err)
	}
	if err := tx.Commit(); err != nil {
		return CompanySwitch{}, fmt.Errorf("deactivate company %d: %w", companyID, err)
	}
	return CompanySwitch{Company: company, HasChanged: switched > 0, DelistedJobs: delistedJobs}, nil
}

// ActivateCompany switches a company on: the next poll reads its board
// again, with no failures counted and no last error. It changes no job: the
// next good fetch lists the jobs it finds again. A company that is already
// on is not an error, and its failures stay; an unknown id is
// ErrUnknownCompany.
func ActivateCompany(ctx context.Context, db *sql.DB, companyID int64) (CompanySwitch, error) {
	switched, err := changedRows(db.ExecContext(ctx, `
		UPDATE companies SET active = 1, consecutive_failures = 0, last_error = NULL
		WHERE id = ? AND active = 0`, companyID))
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("activate company %d: %w", companyID, err)
	}
	company, err := loadCompany(ctx, db, companyID)
	if err != nil {
		return CompanySwitch{}, fmt.Errorf("activate company %d: %w", companyID, err)
	}
	return CompanySwitch{Company: company, HasChanged: switched > 0}, nil
}

// changedRows returns how many rows a statement changed. It takes both
// results of ExecContext, so the call can stand inside the parentheses.
func changedRows(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// rowQuerier is a *sql.DB or a *sql.Tx.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// execer is a *sql.DB or a *sql.Tx that also runs statements.
type execer interface {
	rowQuerier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// loadCompany reads one company; an unknown id is ErrUnknownCompany.
func loadCompany(ctx context.Context, db rowQuerier, companyID int64) (Company, error) {
	var company Company
	err := db.QueryRowContext(ctx, `
		SELECT `+companyColumns+`
		FROM companies
		WHERE id = ?`, companyID).Scan(companyFields(&company)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Company{}, ErrUnknownCompany
	}
	return company, err
}
