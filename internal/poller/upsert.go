package poller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"gogetjob/internal/source"
)

func Upsert(ctx context.Context, jobSource []source.Job, companyID int64, now string, db execer) error {
	seen := make(map[string]bool, len(jobSource))
	for _, job := range jobSource {
		if seen[job.SourceJobID] {
			continue
		}
		seen[job.SourceJobID] = true
		sum := sha256.Sum256([]byte(
			job.Title + "\x00" +
				job.Description + "\x00" + job.Location)) // [32]byte
		contentHash := hex.EncodeToString(sum[:]) // "2cf24dba5fb0a30e..."
		_, err := db.ExecContext(ctx,
			`INSERT INTO jobs
			(company_id, source_job_id, title, location, url,
			description, content_hash, first_seen_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (company_id, source_job_id) DO UPDATE SET
			title 			= excluded.title,
			description 	= excluded.description,
			content_hash 	= excluded.content_hash,
			location 		= excluded.location,
			url 			= excluded.url,
			last_seen_at 	= excluded.last_seen_at,
			delisted_at 	= NULL
			`,
			companyID, job.SourceJobID, job.Title, job.Location, job.URL,
			job.Description, contentHash, now, now,
		)
		if err != nil {
			return fmt.Errorf(
				`error saving jobs into the database: 
				 companyID %d,
				 error code %w`, companyID, err)
		}
	}
	return nil
}
