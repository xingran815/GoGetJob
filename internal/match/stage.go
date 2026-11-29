package match

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// RunPrefilter is the pre-filter stage: it runs decide on every job whose
// applications row is in state 'new' and writes the answer back.
//
//	drop → state 'filtered_out', reason saved
//	keep → state 'detailed', reason NULL
//
// now is the run's clock, written to state_changed_at (UTC RFC 3339).
// All updates are one transaction: a failed run changes nothing, and the
// jobs stay 'new' for the next run. A second run finds no 'new' jobs.
func RunPrefilter(ctx context.Context, db *sql.DB, cfg PrefilterConfig, now time.Time) error {
	// Load first, write after: the rows are closed before the updates start.
	jobs, err := loadNewJobs(ctx, db)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("prefilter: begin: %w", err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	nowStr := now.UTC().Format(time.RFC3339)
	var dropLines []string      // one log line per drop, printed after Commit
	reasons := map[string]int{} // reason → number of jobs dropped by it
	for _, j := range jobs {
		keep, reason := decide(j, cfg)
		state := "detailed"
		if !keep {
			state = "filtered_out"
			reasons[reason]++
			dropLines = append(dropLines,
				fmt.Sprintf("match: prefilter drop job=%d title=%q reason=%s", j.ID, j.Title, reason))
		}
		// "AND state = 'new'": never overwrite a state set since the load.
		if _, err := tx.ExecContext(ctx, `
			UPDATE applications SET state = ?, reason = ?, state_changed_at = ?
			WHERE job_id = ? AND state = 'new'`,
			state, nullIfEmpty(reason), nowStr, j.ID); err != nil {
			return fmt.Errorf("prefilter: update job %d: %w", j.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("prefilter: commit: %w", err)
	}

	// Log only now: after a rollback the log must not show drops that
	// were never saved.
	for _, line := range dropLines {
		log.Print(line)
	}
	dropped := len(dropLines)
	log.Printf("match: prefilter checked=%d dropped=%d kept=%d%s",
		len(jobs), dropped, len(jobs)-dropped, topReasons(reasons, 3))
	return nil
}

// loadNewJobs returns every job waiting in state 'new', in id order.
// A hidden job (is_listed = 0) is loaded like any other. jobs.offices is
// not read: today it only repeats the location.
func loadNewJobs(ctx context.Context, db *sql.DB) ([]Job, error) {
	// COALESCE: a NULL location, type or departments is missing data, read as "".
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       COALESCE(j.departments, '')
		FROM applications a JOIN jobs j ON j.id = a.job_id
		WHERE a.state = 'new'
		ORDER BY j.id`)
	if err != nil {
		return nil, fmt.Errorf("prefilter: load new jobs: %w", err)
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var j Job
		var departments string // JSON array, e.g. ["G&A","Legal"]; "" = NULL
		if err := rows.Scan(&j.ID, &j.Title, &j.Location, &j.EmploymentType, &departments); err != nil {
			return nil, fmt.Errorf("prefilter: load new jobs: scan: %w", err)
		}
		if departments != "" {
			// Unreadable departments are missing data: the job is judged
			// without them, never dropped or skipped because of them.
			if err := json.Unmarshal([]byte(departments), &j.Departments); err != nil {
				log.Printf("match: prefilter job=%d: departments ignored: %v", j.ID, err)
				j.Departments = nil
			}
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("prefilter: load new jobs: %w", err)
	}
	return jobs, nil
}

// topReasons formats the n most frequent drop reasons for the summary
// line, e.g. ` top: "location: us"=412, "title: manager"=96`.
// It returns "" when nothing was dropped.
func topReasons(reasons map[string]int, n int) string {
	if len(reasons) == 0 {
		return ""
	}
	names := make([]string, 0, len(reasons))
	for r := range reasons {
		names = append(names, r)
	}
	// Most frequent first; equal counts by name, so the line is stable.
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(reasons[b], reasons[a]), cmp.Compare(a, b))
	})
	if len(names) > n {
		names = names[:n]
	}
	parts := make([]string, len(names))
	for i, r := range names {
		parts[i] = fmt.Sprintf("%q=%d", r, reasons[r])
	}
	return " top: " + strings.Join(parts, ", ")
}

// nullIfEmpty turns "" into a SQL NULL, so a kept job has no reason
// instead of an empty one.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
