package match

// What a change of the owner's wishes would do, before it is saved (issue
// #76): for the page /profile of the web UI. Nothing here writes. Each
// preview asks the function the next poll asks: decide for the word lists,
// loadGroupsToSend for the alert line. The rules and their tests are in
// preview_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

// PreviewedJob is one job that a change of the word lists would treat in
// another way.
type PreviewedJob struct {
	ID             int64
	Company        string
	Title          string
	Location       string
	State          string         // applications.state, e.g. "kept"
	Reason         string         // the word that drops it, e.g. "title: recruiter"
	Progress       store.Progress // none = the owner has not started to work on it
	IsLiked        bool           // his newest answer is a like
	IsDelisted     bool           // no longer on the company's board
	departments    []string
	employmentType string // jobs.employment_type
}

// IsAlerted reports whether the job had its alert.
func (job PreviewedJob) IsAlerted() bool { return job.State == stateNotified }

// IsScored reports whether the job has a score and no alert: it waits below the
// alert line, or for its turn.
func (job PreviewedJob) IsScored() bool { return job.State == stateScored }

// IsDropped reports whether the pre-filter or the detail stage dropped the job.
func (job PreviewedJob) IsDropped() bool { return job.State == stateFilteredOut }

// IsNew reports whether the next pre-filter run judges the job.
func (job PreviewedJob) IsNew() bool { return job.State == stateNew }

// HasProgress reports whether the owner works on the job, e.g. applied.
func (job PreviewedJob) HasProgress() bool { return job.Progress != store.ProgressNone }

// Matters reports whether the job must not be overlooked in a list: he had an
// alert about it, likes it or works on it.
func (job PreviewedJob) Matters() bool { return job.IsAlerted() || job.IsLiked || job.HasProgress() }

// judge is decide for the job, with the words of cfg.
func (job PreviewedJob) judge(cfg PrefilterConfig) (decision, string) {
	return decide(PrefilterJob{ID: job.ID, Title: job.Title, Departments: job.departments,
		Location: job.Location, EmploymentType: job.employmentType}, cfg)
}

// WordListsPreview is what new word lists would change, compared with the old
// ones. In both lists the jobs that matter come first, then the newest.
type WordListsPreview struct {
	Dropped      []PreviewedJob // not dropped so far; only the new lists drop them
	Kept         []PreviewedJob // dropped so far; only the old lists drop them
	DroppedByOld int            // not dropped so far, but both old and new lists drop them
	NewJobs      int            // jobs in state 'new': the next pre-filter run judges them
}

// PreviewWordLists judges every job with both lists. A delisted job counts
// only when it matters, or when it is in state 'new', where the pre-filter
// judges it too.
func PreviewWordLists(ctx context.Context, db *sql.DB, oldLists, newLists PrefilterConfig) (WordListsPreview, error) {
	jobs, err := loadJobsToPreview(ctx, db)
	if err != nil {
		return WordListsPreview{}, err
	}
	var preview WordListsPreview
	for _, job := range jobs {
		if job.IsNew() {
			preview.NewJobs++
		}
		if job.IsDelisted && !job.IsNew() && !job.Matters() {
			continue
		}
		oldDecision, oldReason := job.judge(oldLists)
		newDecision, newReason := job.judge(newLists)
		switch {
		case !job.IsDropped() && newDecision == decisionDrop && oldDecision == decisionDrop:
			preview.DroppedByOld++
		case !job.IsDropped() && newDecision == decisionDrop:
			job.Reason = newReason
			preview.Dropped = append(preview.Dropped, job)
		case job.IsDropped() && newDecision != decisionDrop && oldDecision == decisionDrop:
			job.Reason = oldReason
			preview.Kept = append(preview.Kept, job)
		}
	}
	for _, list := range [][]PreviewedJob{preview.Dropped, preview.Kept} {
		// Stable: the rest keeps the order of the load, newest first.
		slices.SortStableFunc(list, func(a, b PreviewedJob) int {
			return cmp.Compare(countReasonsToLook(b), countReasonsToLook(a))
		})
	}
	return preview, nil
}

// countReasonsToLook puts the jobs that matter most at the top of a list: one
// he applied to, then one he likes, then one he had an alert about.
func countReasonsToLook(job PreviewedJob) int {
	weight := 0
	if job.HasProgress() {
		weight += 4
	}
	if job.IsLiked {
		weight += 2
	}
	if job.IsAlerted() {
		weight++
	}
	return weight
}

// loadJobsToPreview returns every job of the pipeline, the newest first.
func loadJobsToPreview(ctx context.Context, db *sql.DB) ([]PreviewedJob, error) {
	// COALESCE: a NULL is missing data, read as "", as in loadNewJobs.
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''),
		       COALESCE(j.departments, ''), a.state, COALESCE(p.progress, ?),
		       COALESCE((SELECT f.verdict FROM feedback f WHERE f.job_id = j.id ORDER BY f.id DESC LIMIT 1), '') = ?,
		       j.delisted_at IS NOT NULL
		FROM applications a
		JOIN jobs j              ON j.id = a.job_id
		JOIN companies c         ON c.id = j.company_id
		LEFT JOIN job_progress p ON p.job_id = a.job_id
		ORDER BY j.id DESC`, string(store.ProgressNone), store.VerdictLike)
	if err != nil {
		return nil, fmt.Errorf("preview: load jobs: %w", err)
	}
	defer rows.Close()

	var jobs []PreviewedJob
	for rows.Next() {
		var job PreviewedJob
		var departmentsJSON string
		if err := rows.Scan(&job.ID, &job.Company, &job.Title, &job.Location, &job.employmentType,
			&departmentsJSON, &job.State, &job.Progress, &job.IsLiked, &job.IsDelisted); err != nil {
			return nil, fmt.Errorf("preview: load jobs: scan: %w", err)
		}
		job.departments, _ = util.DecodeList(departmentsJSON) // unreadable = none, as in loadNewJobs
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("preview: load jobs: %w", err)
	}
	return jobs, nil
}

// previewedDays is how far back the preview of an alert line looks.
const previewedDays = 7

// AlertLinePreview is what one alert line does. A job posted in several
// cities counts once everywhere.
type AlertLinePreview struct {
	AlertsLastDays  int // jobs of the last previewedDays days that reach the line: alerted then, or scored then and ready
	TopFitsLastDays int // top fits of them: their alert rings
	ReadyJobs       int // jobs that wait in 'scored' and reach the line
	NextRunSends    int // of the ready ones: what the next run sends, at most cfg.MaxPerRun
}

// PreviewAlertLine says what the thresholds of cfg do. The jobs that the next
// run scores itself come on top of NextRunSends.
func PreviewAlertLine(ctx context.Context, db *sql.DB, cfg NotifyConfig, now time.Time) (AlertLinePreview, error) {
	ready, _, err := loadGroupsToSend(ctx, db, cfg, now)
	if err != nil {
		return AlertLinePreview{}, err
	}
	preview := AlertLinePreview{ReadyJobs: len(ready), NextRunSends: countAllowedSends(len(ready), cfg)}

	bestOverall, err := loadBestOverallOfLastDays(ctx, db, now)
	if err != nil {
		return AlertLinePreview{}, err
	}
	for _, overall := range bestOverall {
		if overall < cfg.MinOverall-overallTolerance {
			continue
		}
		preview.AlertsLastDays++
		if overall >= cfg.TopOverall-overallTolerance {
			preview.TopFitsLastDays++
		}
	}
	return preview, nil
}

// loadBestOverallOfLastDays returns the highest newest score of each job that
// had its alert in the last previewedDays days, or was scored then and can
// still get one. Not a posting that joined the alert of another one, and not
// what the notify stage leaves alone (loadGroupsToSend): a new city of a job
// alerted before, a job with progress, a delisted or a stuck one.
func loadBestOverallOfLastDays(ctx context.Context, db *sql.DB, now time.Time) (map[jobKey]float64, error) {
	alertedJobs, err := loadAlertedJobs(ctx, db, now.Add(-alertedJobSilence))
	if err != nil {
		return nil, err
	}
	since := now.AddDate(0, 0, -previewedDays).UTC().Format(time.RFC3339)
	rows, err := db.QueryContext(ctx, `
		SELECT j.company_id, j.title, s.overall, a.state
		FROM applications a
		JOIN jobs j ON j.id = a.job_id`+newestScoreJoin+`
		WHERE (a.state = ? AND a.reason IS NULL AND a.state_changed_at >= ?)
		   OR (a.state = ? AND s.created_at >= ? AND j.delisted_at IS NULL AND a.attempts < ? AND `+hasNoProgress+`)`,
		stateNotified, since, stateScored, since, maxNotifyAttempts)
	if err != nil {
		return nil, fmt.Errorf("preview: load the scores of the last days: %w", err)
	}
	defer rows.Close()

	bestOverall := map[jobKey]float64{}
	for rows.Next() {
		var job scoredJob
		var state string
		if err := rows.Scan(&job.CompanyID, &job.Alert.Title, &job.Alert.Overall, &state); err != nil {
			return nil, fmt.Errorf("preview: load the scores of the last days: scan: %w", err)
		}
		if _, isAlerted := alertedJobs[job.key()]; isAlerted && state == stateScored {
			continue
		}
		bestOverall[job.key()] = max(bestOverall[job.key()], job.Alert.Overall)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("preview: load the scores of the last days: %w", err)
	}
	return bestOverall, nil
}

// tokenPrices are US dollars for one million tokens.
type tokenPrices struct {
	input, cacheWrite, cacheRead, output float64
}

// pricesByModel are the list prices of Anthropic, as of December 2026. A
// cache write costs 1.25 times the input. A model that is not here has no
// known cost: add a line.
var pricesByModel = map[string]tokenPrices{
	string(anthropic.ModelClaudeOpus5_5):   {input: 4, cacheWrite: 5, cacheRead: 0.20, output: 20},
	string(anthropic.ModelClaudeSonnet5_5): {input: 2, cacheWrite: 2.50, cacheRead: 0.10, output: 10},
}

// recentCallCount is how many scoring calls the cost of one call is taken from.
const recentCallCount = 50

// RescoreCost is what it would cost to score the open alerted jobs again with
// a new profile. The tool never does it by itself.
type RescoreCost struct {
	Jobs    int     // listed jobs that had an alert of their own
	PerJob  float64 // US dollars, the average of the newest calls; 0 = unknown
	Model   string  // the model of those calls; "" = no call is recorded
	IsKnown bool    // PerJob is known
}

// Total is the cost of all jobs, in US dollars.
func (cost RescoreCost) Total() float64 { return float64(cost.Jobs) * cost.PerJob }

// EstimateRescoreCost counts the jobs, and takes the price of a call from the
// newest answered calls to the model that was asked last.
func EstimateRescoreCost(ctx context.Context, db *sql.DB) (RescoreCost, error) {
	var cost RescoreCost
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM applications a
		JOIN jobs j ON j.id = a.job_id
		WHERE a.state = ?
		  AND a.reason IS NULL
		  AND j.delisted_at IS NULL`, stateNotified).Scan(&cost.Jobs)
	if err != nil {
		return RescoreCost{}, fmt.Errorf("preview: count the open alerted jobs: %w", err)
	}

	var calls int
	var input, cacheWrite, cacheRead, output float64
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MAX(requested_model), ''), COALESCE(AVG(input_tokens), 0),
		       COALESCE(AVG(cache_write_tokens), 0), COALESCE(AVG(cache_read_tokens), 0), COALESCE(AVG(output_tokens), 0)
		FROM (SELECT *
		      FROM score_calls
		      WHERE output_tokens > 0
		        AND is_debug = 0
		        AND requested_model = (SELECT requested_model FROM score_calls
		                               WHERE output_tokens > 0 AND is_debug = 0 ORDER BY id DESC LIMIT 1)
		      ORDER BY id DESC
		      LIMIT ?)`, recentCallCount).Scan(&calls, &cost.Model, &input, &cacheWrite, &cacheRead, &output)
	if err != nil {
		return RescoreCost{}, fmt.Errorf("preview: load the newest scoring calls: %w", err)
	}
	prices, isPriceKnown := pricesByModel[cost.Model]
	if calls > 0 && isPriceKnown {
		cost.IsKnown = true
		cost.PerJob = (input*prices.input + cacheWrite*prices.cacheWrite + cacheRead*prices.cacheRead + output*prices.output) / 1e6
	}
	return cost, nil
}

// CheckScoreProfile returns what is wrong with the text of a scoring profile:
// the check poll makes at its start.
func CheckScoreProfile(text string) error {
	_, err := parseScoreProfile(text)
	return err
}
