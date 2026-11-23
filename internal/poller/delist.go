package poller

import (
	"context"
	"fmt"
)

// delist marks this company's still-listed jobs that were not seen in this
// run (last_seen_at before now) as delisted. Call it only after a
// successful fetch and upsert: a failed fetch must never delist anything.
func delist(ctx context.Context, db execer, companyID int64, now string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE jobs SET delisted_at = ?
		WHERE company_id = ? AND delisted_at IS NULL AND last_seen_at < ?`,
		now, companyID, now,
	)
	if err != nil {
		return fmt.Errorf("delist jobs for company %d: %w", companyID, err)
	}
	return nil
}
