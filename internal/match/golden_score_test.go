package match

// The golden set (golden_test.go), part 2: score and alert. Every job with
// check: pass goes through the real scoring and notify stages, in a
// database of its own:
//
//	free (every go test)         recorded answer ─┐
//	paid (ANTHROPIC_LIVE is set) Claude API ──────┴▶ RunScore ──▶ RunNotify ──▶ compare with the rows
//
// So the free part checks all that Go does with an answer: the checks, the
// cap, overall and the alert line. Only the paid part checks the prompt. It
// saves the answers it gets: they are the recorded ones from then on.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/tabwriter"
	"time"
)

// goldenAnswer is profile/golden/answers/<id>.json: one recorded answer.
type goldenAnswer struct {
	RecordedOn    string `json:"recorded_on"` // e.g. "2026-12-17"
	Model         string `json:"model"`
	PromptVersion string `json:"prompt_version"`
	Text          string `json:"text"` // as the model sent it, not checked
}

// goldenResult is what the stages made of one job.
type goldenResult struct {
	overall float64
	isSent  bool   // it got an alert
	err     string // the last failed call or rejected answer; "" = scored
}

// recordedScorer answers with the recorded answers. The key is everything
// the model reads, so an answer never goes to a changed job.
type recordedScorer map[JobToScore]ScoreAnswer

func (recorded recordedScorer) Score(_ context.Context, job JobToScore) (ScoreAnswer, error) {
	answer, ok := recorded[job]
	if !ok {
		return ScoreAnswer{}, fmt.Errorf("no recorded answer for %q: run the paid part (docs/golden-set.md)", job.Title)
	}
	return answer, nil
}

// alertRecorder is a Sender that keeps the alerts.
type alertRecorder struct{ alerts []Alert }

func (recorder *alertRecorder) Send(_ context.Context, alert Alert) (AlertSendFacts, error) {
	recorder.alerts = append(recorder.alerts, alert)
	return AlertSendFacts{}, nil
}

// goldenPath is the file of one job, e.g. profile/golden/jobs/123.txt.
func goldenPath(folder string, jobID int64, extension string) string {
	return filepath.Join(profileDir, "golden", folder, fmt.Sprint(jobID)+extension)
}

// loadGoldenInput returns what the model reads about the job.
func loadGoldenInput(t *testing.T, job goldenJob) JobToScore {
	t.Helper()
	text, err := os.ReadFile(goldenPath("jobs", job.ID, ".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return JobToScore{
		Company: job.Company, Title: job.Title, Location: job.Location,
		EmploymentType: job.EmploymentType, Hidden: job.IsHidden, Text: string(text),
	}
}

// loadRecordedAnswers reads the answers of the jobs that reach the scoring.
// It skips the test when there is none at all: no paid run yet.
func loadRecordedAnswers(t *testing.T, set goldenSet) recordedScorer {
	t.Helper()
	recorded := recordedScorer{}
	for _, job := range set.Jobs {
		if job.Want.Check != "pass" {
			continue
		}
		data, err := os.ReadFile(goldenPath("answers", job.ID, ".json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // its call fails below and names the job
		}
		if err != nil {
			t.Fatal(err)
		}
		var answer goldenAnswer
		if err := json.Unmarshal(data, &answer); err != nil {
			t.Fatalf("answer of %s: %v", job, err)
		}
		recorded[loadGoldenInput(t, job)] = ScoreAnswer{Text: answer.Text, Model: answer.Model, PromptVersion: answer.PromptVersion}
	}
	if len(recorded) == 0 {
		t.Skip("profile/golden/answers is empty: run the paid part once (docs/golden-set.md)")
	}
	return recorded
}

// addGoldenJobs returns a new database with every job that must reach the
// scoring, in state 'detailed', whatever the word filter says about it
// today: a mistake of one stage hides no other.
func addGoldenJobs(t *testing.T, set goldenSet) *sql.DB {
	t.Helper()
	db := newTestDB(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("add a golden job: %v", err)
		}
	}
	for _, job := range set.Jobs {
		if job.Want.Check != "pass" {
			continue
		}
		input := loadGoldenInput(t, job)
		const seenAt = "2026-01-01T00:00:00Z"
		// One companies row per job, with the job's id: simpler than sharing them.
		exec(`INSERT INTO companies (id, name, ats, ats_slug) VALUES (?, ?, 'custom', ?)`, job.ID, input.Company, job.ID)
		exec(`
			INSERT INTO jobs (id, company_id, source_job_id, title, location, employment_type, url, description,
			                  is_listed, content_hash, first_seen_at, last_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'hash', ?, ?)`,
			job.ID, job.ID, job.ID, input.Title, input.Location, input.EmploymentType, job.URL, input.Text,
			!input.Hidden, seenAt, seenAt)
		exec(`INSERT INTO applications (job_id, state, state_changed_at) VALUES (?, ?, ?)`, job.ID, stateDetailed, seenAt)
	}
	return db
}

// scoreGoldenJobs runs the scoring stage with the settings of poll. A job
// whose call failed gets its next tries at once, as in the next polls.
func scoreGoldenJobs(t *testing.T, db *sql.DB, scorer Scorer) {
	t.Helper()
	const noCap = 1_000_000
	cfg := ScoreConfig{
		Scorer: scorer, MaxPerRun: noCap, MaxPerDay: noCap,
		RequestTimeout: DefaultScoreRequestTimeout, Workers: DefaultScoreWorkers, Weights: DefaultScoreWeights,
	}
	for range maxScoreAttempts {
		if err := RunScore(t.Context(), db, cfg, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// notifyGoldenJobs runs the notify stage and returns the alerts, and what
// became of each job.
func notifyGoldenJobs(t *testing.T, db *sql.DB, alertLine float64) ([]Alert, map[int64]goldenResult) {
	t.Helper()
	var recorder alertRecorder
	cfg := NotifyConfig{Sender: &recorder, MinOverall: alertLine, MaxPerRun: 1_000_000}
	if err := RunNotify(t.Context(), db, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}

	rows, err := db.Query(`
		SELECT a.job_id, COALESCE(s.overall, 0), a.state = ?, COALESCE(a.error, '')
		FROM applications a
		LEFT JOIN scores s ON s.job_id = a.job_id`, stateNotified)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	results := map[int64]goldenResult{}
	for rows.Next() {
		var jobID int64
		var result goldenResult
		if err := rows.Scan(&jobID, &result.overall, &result.isSent, &result.err); err != nil {
			t.Fatal(err)
		}
		results[jobID] = result
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return recorder.alerts, results
}

// findScoreMisses compares the results with the score and alert labels.
func findScoreMisses(set goldenSet, results map[int64]goldenResult) []goldenMiss {
	var misses []goldenMiss
	for _, job := range set.Jobs {
		if job.Want.Check != "pass" {
			continue
		}
		result := results[job.ID]
		lowest, highest := job.Want.Score[0]-overallTolerance, job.Want.Score[1]+overallTolerance
		if result.err != "" || result.overall < lowest || result.overall > highest {
			misses = append(misses, goldenMiss{job, stageScore, result.scoreText(), fmt.Sprint(job.Want.Score)})
		}
		if result.alertText() != job.Want.Alert {
			misses = append(misses, goldenMiss{job, stageAlert, result.alertText(), job.Want.Alert})
		}
	}
	return misses
}

// scoreText is the overall with two digits, or why there is none.
func (result goldenResult) scoreText() string {
	if result.err != "" {
		return result.err
	}
	return fmt.Sprintf("%.2f", result.overall)
}

// alertText is the result in the words of the alert label.
func (result goldenResult) alertText() string {
	if result.isSent {
		return "yes"
	}
	return "no"
}

// GoldenAlerts returns the alerts the golden jobs get with the recorded
// answers. Exported for golden_message_test.go: that file is in package
// match_test, because it needs package telegram, which imports this one.
func GoldenAlerts(t *testing.T) []Alert {
	t.Helper()
	captureLog(t)
	set, _ := loadGoldenSet(t)
	recorded := loadRecordedAnswers(t, set)
	db := addGoldenJobs(t, set)
	scoreGoldenJobs(t, db, recorded)
	alerts, _ := notifyGoldenJobs(t, db, set.AlertLine)
	return alerts
}

func TestGolden_ScoreAndAlert(t *testing.T) {
	captureLog(t)
	set, _ := loadGoldenSet(t)
	recorded := loadRecordedAnswers(t, set)
	db := addGoldenJobs(t, set)
	scoreGoldenJobs(t, db, recorded)
	_, results := notifyGoldenJobs(t, db, set.AlertLine)

	wantNoMisses(t, set, findScoreMisses(set, results), stageScore, stageAlert)
	logOldAnswers(t, recorded)
}

// logOldAnswers says how many answers another prompt or profile gave: the
// paid part is due again.
func logOldAnswers(t *testing.T, recorded recordedScorer) {
	t.Helper()
	profile, err := readScoreProfile(filepath.Join(profileDir, "score-profile.md"))
	if err != nil {
		t.Fatal(err)
	}
	oldAnswers := 0
	for _, answer := range recorded {
		if answer.PromptVersion != promptVersion(profile) {
			oldAnswers++
		}
	}
	if oldAnswers > 0 {
		t.Logf("%d of %d recorded answers are from another prompt or profile than %s: run the paid part again",
			oldAnswers, len(recorded), promptVersion(profile))
	}
}

// TestGolden_CatchesARemovedCap runs the stages with overall as the plain
// weighted sum, as if computeOverall had no cap (isRuledOut).
func TestGolden_CatchesARemovedCap(t *testing.T) {
	captureLog(t)
	set, _ := loadGoldenSet(t)
	recorded := loadRecordedAnswers(t, set)
	db := addGoldenJobs(t, set)
	scoreGoldenJobs(t, db, recorded)

	weights := DefaultScoreWeights
	if _, err := db.Exec(`
		UPDATE scores
		SET overall = ? * json_extract(categories, '$.tech_fit.score')
		            + ? * json_extract(categories, '$.role_fit.score')
		            + ? * json_extract(categories, '$.seniority_fit.score')
		            + ? * json_extract(categories, '$.location_fit.score')`,
		weights.TechFit, weights.RoleFit, weights.SeniorityFit, weights.LocationFit); err != nil {
		t.Fatal(err)
	}
	_, results := notifyGoldenJobs(t, db, set.AlertLine)

	wrongAlerts := 0
	for _, miss := range withoutKnownMisses(findScoreMisses(set, results)) {
		if miss.stage == stageAlert && goldenKind(miss.job, set) == "capped" {
			wrongAlerts++
		}
	}
	if wrongAlerts == 0 {
		t.Error("no capped job failed on its alert without the cap")
	}
}

// TestGolden_Live is the paid part: one real scoring call per job with
// check: pass, with the model and effort poll uses by default. It prints
// the expected and the real results and the cost, and saves the answers.
//
//	ANTHROPIC_LIVE=1 go test ./internal/match -run TestGolden_Live -count=1 -v
func TestGolden_Live(t *testing.T) {
	if os.Getenv("ANTHROPIC_LIVE") == "" {
		t.Skip("set ANTHROPIC_LIVE=1 to call the real API (costs money)")
	}
	captureLog(t)
	set, _ := loadGoldenSet(t)
	scorer, err := NewAnthropicScorer("", "", filepath.Join(profileDir, "score-profile.md"))
	if err != nil {
		t.Fatal(err)
	}
	db := addGoldenJobs(t, set)
	defer saveGoldenAnswers(t, db) // also after a stop: those answers are paid for
	scoreGoldenJobs(t, db, scorer)
	_, results := notifyGoldenJobs(t, db, set.AlertLine)

	misses := findScoreMisses(set, results)
	t.Logf("expected and real results:\n%s", formatGoldenTable(set, results, misses))
	logCallCost(t, db)
	logFailedCalls(t, db)
	wantNoMisses(t, set, misses, stageScore, stageAlert)
}

// saveGoldenAnswers writes each job's last answer to its file. A job
// without any answer keeps the file it has.
func saveGoldenAnswers(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`
		SELECT job_id, substr(called_at, 1, 10), model, prompt_version, answer_text
		FROM score_calls
		WHERE id IN (SELECT MAX(id) FROM score_calls WHERE answer_text IS NOT NULL GROUP BY job_id)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if err := os.MkdirAll(filepath.Dir(goldenPath("answers", 0, "")), 0o755); err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var jobID int64
		var answer goldenAnswer
		if err := rows.Scan(&jobID, &answer.RecordedOn, &answer.Model, &answer.PromptVersion, &answer.Text); err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(answer, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath("answers", jobID, ".json"), append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// formatGoldenTable is one line per scored job: the labels, the results,
// and MISS, or "known miss", where they differ.
func formatGoldenTable(set goldenSet, results map[int64]goldenResult, misses []goldenMiss) string {
	verdictByID := map[int64]string{}
	for _, miss := range misses {
		if verdictByID[miss.job.ID] != "MISS" {
			verdictByID[miss.job.ID] = "known miss"
		}
		if miss.job.KnownMiss[miss.stage] == "" {
			verdictByID[miss.job.ID] = "MISS"
		}
	}

	var table strings.Builder
	writer := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "id\tjob\twant\tgot\twant alert\tgot alert\t")
	for _, job := range set.Jobs {
		if job.Want.Check != "pass" {
			continue
		}
		result := results[job.ID]
		fmt.Fprintf(writer, "%d\t%.60s\t%g to %g\t%s\t%s\t%s\t%s\n", job.ID, job.Company+", "+job.Title,
			job.Want.Score[0], job.Want.Score[1], result.scoreText(), job.Want.Alert, result.alertText(), verdictByID[job.ID])
	}
	writer.Flush()
	return table.String()
}

// logFailedCalls logs each call that failed, or whose answer failed a
// check (four zeros, too short a text, ...). Only the last answer of a job
// is saved, and the database is gone after the run: without this line an
// extra call could not be explained.
func logFailedCalls(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`
		SELECT job_id, error
		FROM score_calls
		WHERE error IS NOT NULL
		ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var jobID int64
		var callError string
		if err := rows.Scan(&jobID, &callError); err != nil {
			t.Fatal(err)
		}
		t.Logf("job %d: a call failed: %s", jobID, callError)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// logCallCost logs what the calls in score_calls cost, failed ones
// included, at the prices of claude-sonnet-5-5 in December 2026.
func logCallCost(t *testing.T, db *sql.DB) {
	t.Helper()
	var calls int
	var dollars float64
	if err := db.QueryRow(`
		SELECT COUNT(*),
		       TOTAL(2.00*input_tokens + 2.50*cache_write_tokens + 0.10*cache_read_tokens + 10.00*output_tokens) / 1e6
		FROM score_calls`).Scan(&calls, &dollars); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d calls, about $%.2f", calls, dollars)
}
