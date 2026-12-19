package web

// Rules of the job page (issue #42), asked through the handler, without a
// port:
//
//	the newest score is shown in full, older ones as a list
//	a score that cannot be read gives a note, never a 500
//	text from the company or the model comes out escaped
//	an unknown address or id is a 404
//
// All companies and jobs here are made up.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"gogetjob/internal/board"
	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

const testJobText = "You run GPU clusters.\nUnpaid weekend work is expected."

// testHost is the Host header of every httptest.NewRequest.
const testHost = "example.com"

// testJob is one row of jobs, with its company and its state.
type testJob struct {
	company, title, text, url string
}

func goodJob() testJob {
	return testJob{company: "Examplo Compute", title: "GPU Engineer", text: testJobText, url: "https://jobs.example.test/1"}
}

// testScore is one scores row. resultJSON nil = NULL.
type testScore struct {
	overall        float64
	summary        string
	salary         any // nil = NULL
	promptVersion  string
	createdAt      string
	categoriesJSON string
	resultJSON     any
}

// goodAnswer is an answer that is not capped.
func goodAnswer() match.JobScore {
	return match.JobScore{
		Categories: match.ScoreCategories{
			TechFit:      match.CriterionScore{Score: 9, Evidence: []string{"You run GPU clusters."}, Reason: "Tech reason."},
			RoleFit:      match.CriterionScore{Score: 8, Evidence: []string{"GPU clusters"}, Reason: "Role reason."},
			SeniorityFit: match.CriterionScore{Score: 7, Evidence: []string{"You run"}, Reason: "Seniority reason."},
			LocationFit:  match.CriterionScore{Score: 6, Evidence: []string{"weekend work"}, Reason: "Location reason."},
		},
		RedFlags:        []match.RedFlag{{Flag: "weekend work", Evidence: "Unpaid weekend work is expected."}},
		LocationVerdict: "unclear",
		EmploymentType:  "full_time",
	}
}

// scoreOf is the scores row of answer, as the scoring stage saves it.
func scoreOf(t *testing.T, answer match.JobScore, overall float64) testScore {
	t.Helper()
	categoriesJSON, err := json.Marshal(answer.Categories)
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	return testScore{overall: overall, summary: "Made-up summary.", salary: "90 to 110 k", promptVersion: "score-v3-00000001",
		createdAt: "2026-12-03T08:30:00Z", categoriesJSON: string(categoriesJSON), resultJSON: string(resultJSON)}
}

// newTestDB returns a migrated, empty database and its path.
func newTestDB(t *testing.T) (db *sql.DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) (newID int64) {
	t.Helper()
	result, err := db.Exec(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	newID, _ = result.LastInsertId()
	return newID
}

// addJob adds job in state 'scored' and returns its id.
func addJob(t *testing.T, db *sql.DB, job testJob) int64 {
	t.Helper()
	companyID := mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) VALUES (?, 'greenhouse', ?)`, job.company, job.company)
	jobID := mustExec(t, db, `
		INSERT INTO jobs (company_id, source_job_id, title, url, description, content_hash, first_seen_at, last_seen_at)
		VALUES (?, '1', ?, ?, ?, 'hash', '2026-12-01T06:00:00Z', '2026-12-01T06:00:00Z')`,
		companyID, job.title, job.url, job.text)
	mustExec(t, db, `INSERT INTO applications (job_id, state, state_changed_at) VALUES (?, 'scored', '2026-12-03T08:30:00Z')`, jobID)
	return jobID
}

func addScore(t *testing.T, db *sql.DB, jobID int64, score testScore) {
	t.Helper()
	mustExec(t, db, `
		INSERT INTO scores (job_id, overall, categories, reasoning, salary_estimate, model, prompt_version, created_at, result_json)
		VALUES (?, ?, ?, ?, ?, 'test-model', ?, ?, ?)`,
		jobID, score.overall, score.categoriesJSON, score.summary, score.salary, score.promptVersion, score.createdAt, score.resultJSON)
}

// getPath asks the handler for path and returns the status and the raw body.
func getPath(t *testing.T, db *sql.DB, path string) (status int, body string) {
	t.Helper()
	answer := httptest.NewRecorder()
	NewHandler(db, []string{testHost}, board.Reader{}, ProfileFiles{}).ServeHTTP(answer, httptest.NewRequest(http.MethodGet, path, nil))
	return answer.Code, answer.Body.String()
}

// getJobPage returns the page of job jobID as the reader sees the text:
// "&#39;" is "'" again.
func getJobPage(t *testing.T, db *sql.DB, jobID int64) string {
	t.Helper()
	status, body := getPath(t, db, fmt.Sprintf("/jobs/%d", jobID))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body:\n%s", status, body)
	}
	return html.UnescapeString(body)
}

func wantTexts(t *testing.T, page string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(page, text) {
			t.Errorf("the page lacks %q:\n%s", text, page)
		}
	}
}

func wantNoTexts(t *testing.T, page string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(page, text) {
			t.Errorf("the page has %q, want it without:\n%s", text, page)
		}
	}
}

// ---------------------------------------------------------------------------
// 1. The score
// ---------------------------------------------------------------------------

func TestJobPage_ShowsTheNewestScoreInFull(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	addScore(t, db, jobID, scoreOf(t, goodAnswer(), 7.84))

	page := getJobPage(t, db, jobID)

	wantTexts(t, page,
		`<span class="score">7.8</span>`, "Made-up summary.", "90 to 110 k", "test-model", "score-v3-00000001", "2026-12-03 08:30 UTC",
		"<dd>unclear</dd>", "<dd>full_time</dd>",
		`tech fit <span class="score">9</span>`, "Tech reason.", "<blockquote>You run GPU clusters.</blockquote>",
		`role fit <span class="score">8</span>`, "Role reason.", "<blockquote>GPU clusters</blockquote>",
		`seniority fit <span class="score">7</span>`, "Seniority reason.", "<blockquote>You run</blockquote>",
		`location fit <span class="score">6</span>`, "Location reason.", "<blockquote>weekend work</blockquote>",
		"<p>weekend work</p>", "<blockquote>Unpaid weekend work is expected.</blockquote>")
	wantNoTexts(t, page, "quote not found", "not scored yet", "cannot be shown in full", "Older scores", "deal-breaker")
}

func TestJobPage_OlderScoresAreAList(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	older := scoreOf(t, goodAnswer(), 4.2)
	// Saved first, with the later time: the newest is the highest id.
	older.summary, older.promptVersion, older.createdAt = "Old summary.", "score-v2-00000002", "2026-12-05T07:00:00Z"
	addScore(t, db, jobID, older)
	addScore(t, db, jobID, scoreOf(t, goodAnswer(), 7.8))
	otherJob := goodJob()
	otherJob.company = "Other Examplo"
	addScore(t, db, addJob(t, db, otherJob), scoreOf(t, goodAnswer(), 1.1))

	page := getJobPage(t, db, jobID)

	wantTexts(t, page, `<span class="score">7.8</span>`, "Made-up summary.",
		"<li>2026-12-05 07:00 UTC: 4.2, prompt score-v2-00000002</li>")
	wantNoTexts(t, page, "Old summary.", `<span class="score">4.2</span>`, "1.1")
}

func TestJobPage_JobWithoutAScore(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())

	wantTexts(t, getJobPage(t, db, jobID), "not scored yet", "Examplo Compute", "GPU Engineer", "You run GPU clusters.")
}

func TestJobPage_ScoreThatCannotBeRead(t *testing.T) {
	tests := []struct {
		name       string
		resultJSON any
	}{
		{"result_json is NULL", nil},
		{"result_json is cut off", `{"categories": {"tech_`},
		{"result_json is another JSON value", `[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := newTestDB(t)
			jobID := addJob(t, db, goodJob())
			score := scoreOf(t, goodAnswer(), 7.8)
			score.resultJSON = tt.resultJSON
			addScore(t, db, jobID, score)

			wantTexts(t, getJobPage(t, db, jobID), "this score cannot be shown in full", "7.8", "Made-up summary.")
		})
	}
}

// ---------------------------------------------------------------------------
// 2. The cap and the red flags
// ---------------------------------------------------------------------------

func TestJobPage_Cap(t *testing.T) {
	const cappedLine = "capped at 3"
	dealBreaker := match.RedFlag{Flag: "unpaid work", Evidence: "Unpaid weekend work is expected.", IsDealBreaker: true}
	tests := []struct {
		name    string
		overall float64
		change  func(answer *match.JobScore)
		want    string // a want that does not start with cappedLine: the page must not say cappedLine
	}{
		{"a good job is not capped", 7.8, func(*match.JobScore) {}, ""},
		{"location verdict not_eligible", 3, func(answer *match.JobScore) { answer.LocationVerdict = "not_eligible" },
			"capped at 3: location verdict is not_eligible<"},
		{"two reasons", 3, func(answer *match.JobScore) {
			answer.Categories.SeniorityFit.Score = 1
			answer.RedFlags = []match.RedFlag{dealBreaker}
		}, "capped at 3: seniority fit is 1 (2 or less rules a job out); deal-breaker: unpaid work<"},
		{"a low score without a reason is not capped", 2.5, func(*match.JobScore) {}, ""},
		{"a score saved before the cap existed is above it", 7.4, func(answer *match.JobScore) { answer.Categories.SeniorityFit.Score = 1 },
			"saved without the cap, a new score would get at most 3: seniority fit is 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := newTestDB(t)
			jobID := addJob(t, db, goodJob())
			answer := goodAnswer()
			tt.change(&answer)
			addScore(t, db, jobID, scoreOf(t, answer, tt.overall))

			page := getJobPage(t, db, jobID)

			wantTexts(t, page, tt.want)
			if !strings.HasPrefix(tt.want, cappedLine) {
				wantNoTexts(t, page, cappedLine)
			}
		})
	}
}

func TestJobPage_MarksARedFlagWithAnInventedQuote(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	answer := goodAnswer()
	answer.RedFlags = append(answer.RedFlags,
		match.RedFlag{Flag: "office sleep", Evidence: "You must sleep in the office.", IsDealBreaker: true})
	addScore(t, db, jobID, scoreOf(t, answer, 7.8))

	page := getJobPage(t, db, jobID)

	// Only the second flag carries the mark, and it caps nothing.
	_, afterInvented, _ := strings.Cut(page, "You must sleep in the office.")
	wantTexts(t, afterInvented, "quote not found in the job text")
	if marks := strings.Count(page, "quote not found"); marks != 1 {
		t.Errorf("%d flags carry the mark, want 1", marks)
	}
	wantNoTexts(t, page, "capped at 3")
}

// The quotes are checked against the job text of today. After a change an
// honest quote can be gone and the cap with it, so the page says why.
func TestJobPage_SaysWhenTheJobChangedAfterTheScore(t *testing.T) {
	const note = "the job changed after this score"
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	addScore(t, db, jobID, scoreOf(t, goodAnswer(), 7.8)) // created at 2026-12-03T08:30:00Z

	mustExec(t, db, `UPDATE jobs SET content_changed_at = '2026-12-03T08:30:00Z'`) // the same run
	wantNoTexts(t, getJobPage(t, db, jobID), note)
	mustExec(t, db, `UPDATE jobs SET content_changed_at = '2026-12-03T09:00:00Z', description = 'A new text.'`)
	wantTexts(t, getJobPage(t, db, jobID), note)
}

// ---------------------------------------------------------------------------
// 3. The job
// ---------------------------------------------------------------------------

func TestJobPage_ShowsTheJobAndItsState(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	page := getJobPage(t, db, jobID)
	wantTexts(t, page, "<title>GPU Engineer · Examplo Compute · GoGetJob</title>", `name="viewport"`,
		`<a href="https://jobs.example.test/1"`, "2026-12-01 06:00 UTC", "<dd>scored</dd>",
		"location unknown", "employment type unknown", "<details>", `<div class="job-text">`+testJobText+`</div>`)
	wantNoTexts(t, page, ">hidden<", ">delisted<", "Failed attempts", "Error")

	mustExec(t, db, `UPDATE jobs SET location = 'Example City', employment_type = 'Contract', is_listed = 0,
		delisted_at = '2026-12-04T09:00:00Z', description = NULL`)
	mustExec(t, db, `UPDATE applications SET state = 'filtered_out', reason = 'location: made up', error = 'made-up error', attempts = 2`)
	wantTexts(t, getJobPage(t, db, jobID), "Example City", "Contract", ">hidden<", ">delisted<", "2026-12-04 09:00 UTC",
		"filtered_out (location: made up)", "<dd>made-up error</dd>", "<dd>2</dd>", "no job text yet")
}

func TestJobPage_JobWithoutAnApplicationsRow(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	mustExec(t, db, `DELETE FROM applications`)

	wantTexts(t, getJobPage(t, db, jobID), "<dd>none</dd>")
}

// ---------------------------------------------------------------------------
// 4. Hostile text
// ---------------------------------------------------------------------------

func TestJobPage_ScriptInAnyTextIsEscaped(t *testing.T) {
	script := func(place string) string { return "<script>alert('" + place + "')</script>" }
	db, _ := newTestDB(t)
	jobID := addJob(t, db, testJob{company: script("company"), title: script("title"),
		text: script("text") + script("quote") + script("flag quote"), url: "https://jobs.example.test/" + script("url")})
	answer := goodAnswer()
	answer.Categories.TechFit.Reason = script("reason")
	answer.Categories.TechFit.Evidence = []string{script("quote")}
	answer.RedFlags = []match.RedFlag{{Flag: script("flag"), Evidence: script("flag quote"), IsDealBreaker: true}}
	score := scoreOf(t, answer, 3)
	score.summary, score.salary = script("summary"), script("salary")
	addScore(t, db, jobID, score)
	mustExec(t, db, `UPDATE jobs SET location = ?, employment_type = ?`, script("location"), script("employment type"))
	mustExec(t, db, `UPDATE applications SET reason = ?, error = ?`, script("state reason"), script("error"))

	status, body := getPath(t, db, fmt.Sprintf("/jobs/%d", jobID))

	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	wantNoTexts(t, body, "<script")
	// The job text holds both quotes too, so each must be there twice.
	for _, place := range []string{"quote", "flag quote"} {
		if count := strings.Count(body, "alert(&#39;"+place+"&#39;)"); count != 2 {
			t.Errorf("%s is on the page %d times, want 2: in the score and in the job text", place, count)
		}
	}
	for _, place := range []string{"company", "title", "text", "reason", "quote", "flag", "flag quote", "summary", "salary", "url",
		"location", "employment type", "state reason", "error"} {
		wantTexts(t, body, "&lt;script&gt;alert(&#39;"+place+"&#39;)&lt;/script&gt;")
	}
}

func TestJobPage_PostingURLIsALinkOnlyWithHTTP(t *testing.T) {
	tests := []struct {
		url      string
		wantLink bool
	}{
		{"https://jobs.example.test/1", true},
		{"http://jobs.example.test/1", true},
		{"javascript:alert(1)", false},
		{"data:text/html,hello", false},
		{"//jobs.example.test/1", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			db, _ := newTestDB(t)
			job := goodJob()
			job.url = tt.url
			page := getJobPage(t, db, addJob(t, db, job))

			wantTexts(t, page, tt.url)
			if hasLink := strings.Contains(page, "<a "); hasLink != tt.wantLink {
				t.Errorf("page has a link = %v, want %v", hasLink, tt.wantLink)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 5. Addresses
// ---------------------------------------------------------------------------

func TestHandler_UnknownAddressIs404(t *testing.T) {
	db, _ := newTestDB(t)
	addJob(t, db, goodJob())
	for _, path := range []string{"/jobs/999", "/jobs/0", "/jobs/-1", "/jobs/abc", "/jobs/1x", "/jobs/99999999999999999999",
		"/jobs/1/more", "/jobs/", "/jobs", "/", "/static/", "/static/other.css"} {
		if status, _ := getPath(t, db, path); status != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404", path, status)
		}
	}
}

func TestHandler_ServesTheCSSThePageNames(t *testing.T) {
	db, _ := newTestDB(t)
	wantTexts(t, getJobPage(t, db, addJob(t, db, goodJob())), `href="/static/style.css"`)

	answer := httptest.NewRecorder()
	NewHandler(db, []string{testHost}, board.Reader{}, ProfileFiles{}).ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))

	if contentType := answer.Header().Get("Content-Type"); answer.Code != http.StatusOK || !strings.HasPrefix(contentType, "text/css") {
		t.Errorf("status = %d, content type = %q, want 200 and text/css", answer.Code, contentType)
	}
}

func TestHandler_DatabaseErrorIs500WithoutItsText(t *testing.T) {
	db, _ := newTestDB(t)
	db.Close()
	status, body := getPath(t, db, "/jobs/1")
	if status != http.StatusInternalServerError || strings.Contains(body, "database") {
		t.Errorf("status = %d, body = %q, want 500 without the error's text", status, body)
	}
}

// The path is written twice, in match (the alert) and here (the route).
func TestJobPage_TheLinkInAnAlertOpensIt(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	addScore(t, db, jobID, scoreOf(t, goodAnswer(), 7.8))
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = NewHandler(db, []string{server.Listener.Addr().String()}, board.Reader{}, ProfileFiles{})
	server.Start()
	defer server.Close()

	var link string
	keepLink := func(alert match.Alert) string { link = alert.JobPageURL; return "" }
	if err := match.RunNotifyDebug(t.Context(), db, jobID, match.NotifyConfig{BaseURL: server.URL}, keepLink, io.Discard); err != nil {
		t.Fatal(err)
	}
	answer, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	if answer.StatusCode != http.StatusOK {
		t.Errorf("GET %s: status = %d, want 200", link, answer.StatusCode)
	}
	wantTexts(t, string(body), "GPU Engineer")
}

// ---------------------------------------------------------------------------
// 6. poll writes at the same time
// ---------------------------------------------------------------------------

// EXCLUSIVE: in WAL mode readers go on; in any other mode they would wait
// and fail with "database is locked".
func TestJobPage_ReadsWhileAnotherConnectionWrites(t *testing.T) {
	db, path := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	pollDB, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pollDB.Close()
	writer, err := pollDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	write := func(statement string) {
		t.Helper()
		if _, err := writer.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	write(`BEGIN EXCLUSIVE`)
	write(`UPDATE jobs SET title = 'New Title'`)
	wantTexts(t, getJobPage(t, db, jobID), "GPU Engineer") // the write is not committed yet
	write(`COMMIT`)
	wantTexts(t, getJobPage(t, db, jobID), "New Title")
}
