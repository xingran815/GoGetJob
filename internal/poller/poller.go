package poller

import (
	"database/sql"
	"fmt"
)

func bookKeeping(success bool, companyID int64, start string, stop string, db *sql.DB) error {
	if success {
		_, err := db.Exec(
			`UPDATE companies SET last_polled_at = ?,
			last_success_at = ?,
			consecutive_failures = 0 WHERE id = ?`,
			start, stop, companyID,
		)
		if err != nil {
			return fmt.Errorf("error updaing polling bookkeeping: code %w", err)
		}
	} else {
		_, err := db.Exec(
			`UPDATE companies SET last_polled_at = ?,
			consecutive_failures = consecutive_failures + 1
			 WHERE id = ?`,
			start, companyID,
		)
		if err != nil {
			return fmt.Errorf("error updaing polling bookkeeping: code %w", err)
		}
	}
	return nil
}
