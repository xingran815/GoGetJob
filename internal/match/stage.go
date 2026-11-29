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

// States of an applications row that the pre-filter reads or writes
// (applications.state in the DB).
const (
	stateNew         = "new"          // waits to be judged
	stateDetailed    = "detailed"     // kept: ready for scoring
	stateFilteredOut = "filtered_out" // dropped, with a reason
)

// topReasonCount is how many drop reasons the summary log line shows.
const topReasonCount = 3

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

	changedAt := now.UTC().Format(time.RFC3339)
	var dropLogLines []string             // one log line per drop, printed after Commit
	dropCountByReason := map[string]int{} // reason → number of jobs dropped by it
	for _, job := range jobs {
		result, reason := decide(job, cfg)
		newState := stateDetailed
		if result == decisionDrop {
			newState = stateFilteredOut
			dropCountByReason[reason]++
			dropLogLines = append(dropLogLines,
				fmt.Sprintf("match: prefilter drop job=%d title=%q reason=%s", job.ID, job.Title, reason))
		}
		// "AND state = stateNew": never overwrite a state set since the load.
		if _, err := tx.ExecContext(ctx, `
			UPDATE applications
			SET state = ?, reason = ?, state_changed_at = ?
			WHERE job_id = ? AND state = ?`,
			newState, nullIfEmpty(reason), changedAt, job.ID, stateNew); err != nil {
			return fmt.Errorf("prefilter: update job %d: %w", job.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("prefilter: commit: %w", err)
	}

	// Log only now: after a rollback the log must not show drops that
	// were never saved.
	for _, line := range dropLogLines {
		log.Print(line)
	}
	dropped := len(dropLogLines)
	log.Printf("match: prefilter checked=%d dropped=%d kept=%d%s",
		len(jobs), dropped, len(jobs)-dropped, formatTopReasons(dropCountByReason, topReasonCount))
	return nil
}

// loadNewJobs returns every job waiting in state 'new', in id order.
// A hidden job (is_listed = 0) is loaded like any other. jobs.offices is
// not read: today it only repeats the location.
func loadNewJobs(ctx context.Context, db *sql.DB) ([]PrefilterJob, error) {
	// COALESCE: a NULL location, type or departments is missing data, read as "".
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       COALESCE(j.departments, '')
		FROM applications a
		JOIN jobs j ON j.id = a.job_id
		WHERE a.state = ?
		ORDER BY j.id`, stateNew)
	if err != nil {
		return nil, fmt.Errorf("prefilter: load new jobs: %w", err)
	}
	defer rows.Close()

	var jobs []PrefilterJob
	for rows.Next() {
		var job PrefilterJob
		var departmentsJSON string // e.g. ["G&A","Legal"]; "" = NULL
		if err := rows.Scan(&job.ID, &job.Title, &job.Location, &job.EmploymentType, &departmentsJSON); err != nil {
			return nil, fmt.Errorf("prefilter: load new jobs: scan: %w", err)
		}
		if departmentsJSON != "" {
			// Unreadable departments are missing data: the job is judged
			// without them, never dropped or skipped because of them.
			if err := json.Unmarshal([]byte(departmentsJSON), &job.Departments); err != nil {
				log.Printf("match: prefilter job=%d: departments ignored: %v", job.ID, err)
				job.Departments = nil
			}
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("prefilter: load new jobs: %w", err)
	}
	return jobs, nil
}

// formatTopReasons formats the count most frequent drop reasons for the
// summary line, e.g. ` top: "location: us"=412, "title: manager"=96`.
// It returns "" when nothing was dropped.
func formatTopReasons(dropCountByReason map[string]int, count int) string {
	if len(dropCountByReason) == 0 {
		return ""
	}
	sortedReasons := make([]string, 0, len(dropCountByReason))
	for reason := range dropCountByReason {
		sortedReasons = append(sortedReasons, reason)
	}
	// Most frequent first; equal counts by name, so the line is stable.
	slices.SortFunc(sortedReasons, func(a, b string) int {
		return cmp.Or(cmp.Compare(dropCountByReason[b], dropCountByReason[a]), cmp.Compare(a, b))
	})
	if len(sortedReasons) > count {
		sortedReasons = sortedReasons[:count]
	}
	entries := make([]string, len(sortedReasons))
	for i, reason := range sortedReasons {
		entries[i] = fmt.Sprintf("%q=%d", reason, dropCountByReason[reason])
	}
	return " top: " + strings.Join(entries, ", ")
}

// nullIfEmpty turns "" into a SQL NULL, so a kept job has no reason
// instead of an empty one.
func nullIfEmpty(text string) any {
	if text == "" {
		return nil
	}
	return text
}
