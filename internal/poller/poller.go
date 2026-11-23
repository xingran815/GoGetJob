package poller

import (
	"context"
	"fmt"
)

func bookKeeping(ctx context.Context, success bool, companyID int64, now string, db execer) error {
	if success {
		_, err := db.ExecContext(ctx,
			`UPDATE companies SET last_polled_at = ?,
			last_success_at = ?,
			consecutive_failures = 0 WHERE id = ?`,
			now, now, companyID,
		)
		if err != nil {
			return fmt.Errorf("error updaing polling bookkeeping: code %w", err)
		}
	} else {
		_, err := db.ExecContext(ctx,
			`UPDATE companies SET last_polled_at = ?,
			consecutive_failures = consecutive_failures + 1
			 WHERE id = ?`,
			now, companyID,
		)
		if err != nil {
			return fmt.Errorf("error updaing polling bookkeeping: code %w", err)
		}
	}
	return nil
}
