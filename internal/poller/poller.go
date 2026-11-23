package poller

import (
	"context"
	"fmt"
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
