package poller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"gogetjob/internal/source"
)

// upsert inserts each job of one company, or updates it if
// (company_id, source_job_id) already exists. Every job it sees gets
// last_seen_at = now, and a job that comes back is listed again
// (delisted_at = NULL). first_seen_at is set only on insert. is_listed
// follows the ATS (0 = hidden on the board, still open).
func upsert(ctx context.Context, db execer, companyID int64, jobs []source.Job, now string) error {
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		if seen[job.SourceJobID] {
			continue // same ID twice in one fetch: keep the first
		}
		seen[job.SourceJobID] = true

		_, err := db.ExecContext(ctx, `
			INSERT INTO jobs (company_id, source_job_id, title, location, url,
			                  description, content_hash, first_seen_at, last_seen_at,
			                  is_listed)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (company_id, source_job_id) DO UPDATE SET
			    title        = excluded.title,
			    location     = excluded.location,
			    url          = excluded.url,
			    description  = excluded.description,
			    content_hash = excluded.content_hash,
			    last_seen_at = excluded.last_seen_at,
			    is_listed    = excluded.is_listed,
			    delisted_at  = NULL`,
			companyID, job.SourceJobID, job.Title, job.Location, job.URL,
			job.Description, contentHash(job), now, now,
			!job.Hidden, // column is_listed: 1 = shown on the board
		)
		if err != nil {
			return fmt.Errorf("upsert job %s for company %d: %w", job.SourceJobID, companyID, err)
		}
	}
	return nil
}

// contentHash is a fingerprint of the parts of a job a person reads:
// it changes when the title, description or location changes.
// The "\x00" separators keep ("ab", "c") and ("a", "bc") apart.
func contentHash(job source.Job) string {
	sum := sha256.Sum256([]byte(job.Title + "\x00" + job.Description + "\x00" + job.Location))
	return hex.EncodeToString(sum[:])
}
