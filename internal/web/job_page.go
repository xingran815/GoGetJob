package web

// The job page, GET /jobs/{id}: one job, its state, like and dislike, its
// progress with the history, its newest score in full and its older scores
// as a list. An alert links to it (notify.base_url). The rules and their
// tests are in job_page_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

var jobTemplate = parsePage("job.html")

// jobPage is what templates/job.html shows.
type jobPage struct {
	Job             jobDetails
	Feedback        *store.Feedback        // the answer that counts; nil = none yet
	ProgressChanges []store.ProgressChange // newest first
	NewestScore     *newestScore           // nil = not scored yet
	OlderScores     []scoreRow             // newest first
}

// jobDetails is one job with its company and its applications row. "" =
// unknown, or NULL in the database.
type jobDetails struct {
	ID             int64
	Company        string
	Title          string
	Location       string
	EmploymentType string // as the ATS writes it, e.g. "Full-time"
	IsHidden       bool   // the company hid the job from its public board (is_listed = 0)
	DelistedAt     string
	PostingURL     string
	FirstSeenAt    string
	ChangedAt      string // the last change of title, location or text (content_changed_at)
	Text           string // jobs.description, plain text
	State          string // "" = the job has no applications row
	StateReason    string // why it was filtered out, e.g. "location: US only", or why it had no alert of its own: "same job as 4812"
	StateError     string // the last failed try
	Attempts       int    // failed tries since the last success
	Progress       store.Progress
}

// HasWebLink reports whether PostingURL may be a link. The company writes
// it, so "javascript:…" must stay plain text.
func (job jobDetails) HasWebLink() bool {
	return strings.HasPrefix(job.PostingURL, "http://") || strings.HasPrefix(job.PostingURL, "https://")
}

// scoreRow is one scores row: its plain columns, and two that hold JSON.
type scoreRow struct {
	ID             int64
	Overall        float64
	Summary        string // scores.reasoning
	SalaryText     string // scores.salary_estimate; "" = the job text names none
	Model          string
	PromptVersion  string
	CreatedAt      string
	CategoriesJSON string
	ResultJSON     string // "" = NULL
}

// newestScore is the score the page shows in full.
type newestScore struct {
	scoreRow
	IsJobChanged bool              // the job changed after this score: its quotes are checked against a newer text
	Details      *match.SavedScore // what the JSON columns say; nil = they cannot be read
}

// IsCapped reports whether the cap of #63 holds for this score. A score
// saved before #63 can be above the cap although a rule holds.
func (score newestScore) IsCapped() bool {
	return len(score.Details.CapReasons) > 0 && score.Overall <= score.Details.MaxOverall
}

// namedCategory is one of the four categories with the name to show.
type namedCategory struct {
	Name string
	match.CriterionScore
}

// Categories lists the four categories in the order of the alert.
func (score newestScore) Categories() []namedCategory {
	categories := score.Details.Categories
	return []namedCategory{
		{"tech fit", categories.TechFit},
		{"role fit", categories.RoleFit},
		{"seniority fit", categories.SeniorityFit},
		{"location fit", categories.LocationFit},
	}
}

// jobPageHandler answers GET /jobs/{id}.
type jobPageHandler struct {
	db *sql.DB
}

// ServeHTTP answers 404 for an id that is no number or names no job.
func (handler jobPageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	page, err := loadJobPage(r.Context(), handler.db, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		answerServerError(w, err)
		return
	}
	renderPage(w, jobTemplate, page)
}

// loadJobPage reads everything the page of job jobID shows. An unknown id
// is an error that wraps sql.ErrNoRows.
func loadJobPage(ctx context.Context, db *sql.DB, jobID int64) (jobPage, error) {
	job, err := loadJobDetails(ctx, db, jobID)
	if err != nil {
		return jobPage{}, err
	}
	feedback, err := store.LoadNewestFeedback(ctx, db, jobID)
	if err != nil {
		return jobPage{}, err
	}
	progressChanges, err := store.LoadProgressChanges(ctx, db, jobID)
	if err != nil {
		return jobPage{}, err
	}
	scores, err := loadScoreRows(ctx, db, jobID)
	if err != nil {
		return jobPage{}, err
	}
	page := jobPage{Job: job, Feedback: feedback, ProgressChanges: progressChanges}
	if len(scores) == 0 {
		return page, nil
	}

	// Both times are UTC RFC 3339 text, so they compare correctly as strings.
	page.NewestScore = &newestScore{scoreRow: scores[0], IsJobChanged: job.ChangedAt > scores[0].CreatedAt}
	page.OlderScores = scores[1:]
	details, err := match.ReadSavedScore(scores[0].CategoriesJSON, scores[0].ResultJSON, job.Text)
	if err != nil {
		// The page says so and shows the plain columns.
		log.Printf("web: job page job=%d scores_id=%d cannot be shown in full: %v", jobID, scores[0].ID, err)
		return page, nil
	}
	page.NewestScore.Details = &details
	return page, nil
}

// loadJobDetails reads one job, whatever its state, listed or not.
func loadJobDetails(ctx context.Context, db *sql.DB, jobID int64) (jobDetails, error) {
	job := jobDetails{ID: jobID}
	// LEFT JOIN: a job delisted before migration 003 has no applications row,
	// and a job nobody has started to work on has no job_progress row.
	err := db.QueryRowContext(ctx, `
		SELECT c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''), j.is_listed = 0,
		       COALESCE(j.delisted_at, ''), j.url, j.first_seen_at, COALESCE(j.content_changed_at, ''), COALESCE(j.description, ''),
		       COALESCE(a.state, ''), COALESCE(a.reason, ''), COALESCE(a.error, ''), COALESCE(a.attempts, 0),
		       COALESCE(p.progress, ?)
		FROM jobs j
		JOIN companies c         ON c.id = j.company_id
		LEFT JOIN applications a ON a.job_id = j.id
		LEFT JOIN job_progress p ON p.job_id = j.id
		WHERE j.id = ?`, store.ProgressNone, jobID).Scan(
		&job.Company, &job.Title, &job.Location, &job.EmploymentType, &job.IsHidden,
		&job.DelistedAt, &job.PostingURL, &job.FirstSeenAt, &job.ChangedAt, &job.Text,
		&job.State, &job.StateReason, &job.StateError, &job.Attempts, &job.Progress)
	if err != nil {
		return jobDetails{}, fmt.Errorf("load job %d: %w", jobID, err)
	}
	return job, nil
}

// loadScoreRows reads every score of one job, the one saved last first:
// the highest id, as the alerts choose it.
func loadScoreRows(ctx context.Context, db *sql.DB, jobID int64) ([]scoreRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, overall, reasoning, COALESCE(salary_estimate, ''), model, prompt_version, created_at,
		       categories, COALESCE(result_json, '')
		FROM scores
		WHERE job_id = ?
		ORDER BY id DESC`, jobID)
	if err != nil {
		return nil, fmt.Errorf("load scores of job %d: %w", jobID, err)
	}
	defer rows.Close()

	var scores []scoreRow
	for rows.Next() {
		var score scoreRow
		if err := rows.Scan(&score.ID, &score.Overall, &score.Summary, &score.SalaryText, &score.Model, &score.PromptVersion, &score.CreatedAt,
			&score.CategoriesJSON, &score.ResultJSON); err != nil {
			return nil, fmt.Errorf("load scores of job %d: scan: %w", jobID, err)
		}
		scores = append(scores, score)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load scores of job %d: %w", jobID, err)
	}
	return scores, nil
}
