package poller

import (
	"context"
	"fmt"
)

func Delist(ctx context.Context, companyID int64, now string, db execer) error {
	_, err := db.ExecContext(ctx,
		`UPDATE jobs SET delisted_at = ?
		WHERE company_id = ? AND delisted_at IS NULL AND last_seen_at < ?`,
		now, companyID, now)
	if err != nil {
		return fmt.Errorf(
			`error delisting jobs in the database:
			 companyID %d,
			 error code %w`, companyID, err)
	}

	return nil
}
