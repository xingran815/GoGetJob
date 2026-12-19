package web

// Rules of the company list (issue #75), asked through the handler,
// without a port:
//
//	every company is in the list once: failing ones first, the ones that are off last
//	switching uses the functions of `gogetjob company deactivate` / `activate`
//	a name or an error text comes out escaped
//	a form from another site changes nothing
//
// Adding a company: company_add_test.go. All companies here are made up.

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// testCompany is one row of companies. A zero lastGoodRead = never read.
type testCompany struct {
	name         string
	isOff        bool
	lastGoodRead time.Duration // how long ago
	added        time.Duration // how long ago
	lastError    any           // nil = NULL
}

// addCompany adds company, a greenhouse board, and returns its id.
func addCompany(t *testing.T, db *sql.DB, company testCompany) int64 {
	t.Helper()
	timeAgo := func(age time.Duration) string { return time.Now().Add(-age).UTC().Format(time.RFC3339) }
	var lastSuccessAt any
	if company.lastGoodRead > 0 {
		lastSuccessAt = timeAgo(company.lastGoodRead)
	}
	return mustExec(t, db, `
		INSERT INTO companies (name, ats, ats_slug, active, last_success_at, created_at, last_error)
		VALUES (?, 'greenhouse', ?, ?, ?, ?, ?)`,
		company.name, company.name, !company.isOff, lastSuccessAt, timeAgo(company.added), company.lastError)
}

// getCompaniesPage returns the raw page.
func getCompaniesPage(t *testing.T, db *sql.DB) string {
	t.Helper()
	status, body := getPath(t, db, "/companies")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body:\n%s", status, body)
	}
	return body
}

// companyItem returns the part of the page about one company, as the
// reader sees the text.
func companyItem(t *testing.T, page string, companyID int64) string {
	t.Helper()
	_, item, found := strings.Cut(page, fmt.Sprintf(`<li id="company-%d">`, companyID))
	if !found {
		t.Fatalf("company %d is not on the page:\n%s", companyID, page)
	}
	item, _, _ = strings.Cut(item, "</li>")
	return strings.Join(strings.Fields(html.UnescapeString(item)), " ")
}

func TestCompaniesPage_ShowsEveryCompanyFailingOnesFirst(t *testing.T) {
	const day = 24 * time.Hour
	db, _ := newTestDB(t)
	off := addCompany(t, db, testCompany{name: "Acme Off", isOff: true, lastGoodRead: 9 * day, added: 90 * day})
	healthy := addCompany(t, db, testCompany{name: "beta", lastGoodRead: 12 * time.Minute, added: 90 * day})
	fresh := addCompany(t, db, testCompany{name: "Alpha", added: 3 * time.Hour})
	failing := addCompany(t, db, testCompany{name: "Failing", lastGoodRead: day + time.Hour, added: 90 * day, lastError: "status 503"})
	failingLonger := addCompany(t, db, testCompany{name: "Failing longer", added: 4*day + time.Hour, lastError: "status 404: board not found"})

	page := getCompaniesPage(t, db)

	lastPosition := -1
	for _, companyID := range []int64{failingLonger, failing, fresh, healthy, off} {
		position := strings.Index(page, fmt.Sprintf(`id="company-%d"`, companyID))
		if position <= lastPosition {
			t.Errorf("company %d is missing or too early in the list", companyID)
		}
		lastPosition = position
	}
	wantTexts(t, page, "Failing 2</a>", "Active 2</a>", "Off 1</a>")
	wantTexts(t, companyItem(t, page, failingLonger), "Failing longer", "greenhouse/Failing longer", "failing for 4 days: never read, added 20", "last error: status 404: board not found", "Switch off")
	wantTexts(t, companyItem(t, page, failing), "failing for 1 day: last good read 20", "last error: status 503")
	wantTexts(t, companyItem(t, page, healthy), "read 12 min ago", "open 0 · alerts 0 · liked 0", "Switch off")
	wantNoTexts(t, companyItem(t, page, healthy), "failing", "last error")
	wantTexts(t, companyItem(t, page, fresh), "not read yet, added 3 h ago")
	wantTexts(t, companyItem(t, page, off), "read 9 days ago", "Switch on")
}

func TestCompaniesPage_ShowsWhatACompanyHasBrought(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob())
	addScore(t, db, jobID, scoreOf(t, goodAnswer(), 8))
	mustExec(t, db, `
		INSERT INTO jobs (company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
		VALUES (1, '2', 't', 'u', 'h', '2026-12-01T06:00:00Z', '2026-12-01T06:00:00Z'), (1, '3', 't', 'u', 'h', '2026-12-01T06:00:00Z', '2026-12-01T06:00:00Z')`)
	mustExec(t, db, `INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, duration_ms)
		SELECT id, '2026-12-03T09:00:00Z', 1, 'text', 1 FROM jobs LIMIT 2`)
	mustExec(t, db, `INSERT INTO feedback (job_id, verdict) VALUES (?, 'like')`, jobID)

	wantTexts(t, companyItem(t, getCompaniesPage(t, db), 1), "open 3 · alerts 2 · liked 1")
}

func TestCompaniesPage_HostileTextIsEscaped(t *testing.T) {
	const script = `<script>alert(1)</script>`
	db, _ := newTestDB(t)
	addCompany(t, db, testCompany{name: "Name " + script, added: time.Hour, lastError: "error " + script})

	page := getCompaniesPage(t, db)

	wantNoTexts(t, page, "<script")
	wantTexts(t, page, "Name &lt;script&gt;", "error &lt;script&gt;")
}

func TestCompaniesPage_UnreadableTimeIsNotAHealthyBoard(t *testing.T) {
	db, _ := newTestDB(t)
	companyID := addCompany(t, db, testCompany{name: "Acme", added: time.Hour})
	mustExec(t, db, `UPDATE companies SET last_success_at = 'yesterday'`)

	page := getCompaniesPage(t, db)

	wantTexts(t, page, "Failing 1</a>")
	wantTexts(t, companyItem(t, page, companyID), "read yesterday")
}

func TestCompaniesPage_DatabaseErrorIs500(t *testing.T) {
	db, _ := newTestDB(t)
	db.Close()
	if status, _ := getPath(t, db, "/companies"); status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}
}

// ---------------------------------------------------------------------------
// Switching off and on
// ---------------------------------------------------------------------------

// countingBoard is a fake board without jobs that counts its reads.
type countingBoard struct{ reads int }

func (*countingBoard) Name() string { return "greenhouse" }

func (board *countingBoard) Fetch(context.Context, string) ([]source.Job, error) {
	board.reads++
	return []source.Job{}, nil
}

func TestCompanySwitch_PollSkipsACompanyThatIsOff(t *testing.T) {
	db, _ := newTestDB(t)
	jobID := addJob(t, db, goodJob()) // of company 1
	fakeBoard := &countingBoard{}
	companyPoller := poller.New(db, map[string]source.Source{"greenhouse": fakeBoard}, poller.Config{})
	steps := []struct {
		action    string
		wantReads int    // of the next poll
		wantOpen  string // right after the switch: off delists the jobs at once
	}{
		{"deactivate", 0, "open 0"},
		{"activate", 1, "open 0"},
	}
	for _, step := range steps {
		wantTexts(t, companyItem(t, getCompaniesPage(t, db), 1), `action="/companies/1/`+step.action+`"`)
		answer := postForm(db, "/companies/1/"+step.action, nil, nil)
		if answer.Code != http.StatusSeeOther || answer.Header().Get("Location") != "/companies#company-1" {
			t.Errorf("%s: status %d, Location %q; want 303 back to the company", step.action, answer.Code, answer.Header().Get("Location"))
		}
		wantTexts(t, companyItem(t, getCompaniesPage(t, db), 1), step.wantOpen)

		fakeBoard.reads = 0
		if err := companyPoller.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if fakeBoard.reads != step.wantReads {
			t.Errorf("after %s the poll read the board %d times, want %d", step.action, fakeBoard.reads, step.wantReads)
		}
	}
	if status, _ := getPath(t, db, fmt.Sprintf("/jobs/%d", jobID)); status != http.StatusOK {
		t.Errorf("the job page: status %d, want 200: nothing is deleted", status)
	}
}

func TestCompanySwitch_WrongRequestChangesNothing(t *testing.T) {
	db, _ := newTestDB(t)
	companyID := addCompany(t, db, testCompany{name: "Acme", added: time.Hour})
	path := fmt.Sprintf("/companies/%d/deactivate", companyID)
	tests := []struct {
		name       string
		path       string
		header     map[string]string
		wantStatus int
	}{
		{"unknown company", "/companies/999/deactivate", nil, http.StatusNotFound},
		{"unknown company, on", "/companies/999/activate", nil, http.StatusNotFound},
		{"id that is no number", "/companies/acme/deactivate", nil, http.StatusNotFound},
		{"another site", path, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
	}
	for _, test := range tests {
		if answer := postForm(db, test.path, nil, test.header); answer.Code != test.wantStatus {
			t.Errorf("%s: status = %d, want %d", test.name, answer.Code, test.wantStatus)
		}
	}
	if status, _ := getPath(t, db, path); status != http.StatusMethodNotAllowed {
		t.Errorf("GET: status = %d, want 405: a link must not switch", status)
	}
	companies, err := store.ListCompanies(t.Context(), db)
	if err != nil || !companies[0].Active {
		t.Errorf("companies = %+v, %v; want Acme still on", companies, err)
	}
}
