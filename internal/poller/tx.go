package poller

import (
	"database/sql"
	"fmt"
	"gogetjob/internal/source"
)

// execer is anything that can run a SQL statement. Both *sql.DB and
// *sql.Tx have this method, so upsert/delist/bookkeeping accept either:
// a plain DB (each statement on its own) or a transaction (all together).
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// saveFetch stores one company's successful fetch in a single transaction:
// upsert its jobs, delist the ones not seen this run, mark the company as
// polled successfully. If any step fails, Rollback undoes all of them, so
// the DB never holds a half-saved company.
func saveFetch(db *sql.DB, companyID int64, jobs []source.Job, now string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx for company %d: %w", companyID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	if err := Upsert(jobs, companyID, now, tx); err != nil {
		return err
	}
	if err := Delist(companyID, now, tx); err != nil {
		return err
	}
	if err := bookKeeping(true, companyID, now, now, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx for company %d: %w", companyID, err)
	}
	return nil
}
