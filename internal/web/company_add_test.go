package web

// Rules of adding a company (issue #75):
//
//	nothing is saved before the confirmation of a good check
//	a form that cannot become a company sends no request
//	the board is read once: a second click starts nothing new
//	the first 429 ends the check
//	a form from another site starts and saves nothing
//
// The boards are fakes: no test sends a request.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// fakeBoard is a board with jobCount jobs. With mayAnswer set, a read waits
// until it is closed.
type fakeBoard struct {
	jobCount  int
	err       error
	mayAnswer chan struct{}
	reads     atomic.Int64
}

func (*fakeBoard) Name() string { return "greenhouse" }

func (board *fakeBoard) Fetch(ctx context.Context, _ string) ([]source.Job, error) {
	board.reads.Add(1)
	if board.mayAnswer != nil {
		select {
		case <-board.mayAnswer:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return make([]source.Job, board.jobCount), board.err
}

// fakeSitemap is a JSON-LD board whose list holds jobURLs.
type fakeSitemap struct {
	fakeBoard
	jobURLs []string
}

func (sitemap *fakeSitemap) ListJobURLs(context.Context, string) ([]string, error) {
	return sitemap.jobURLs, nil
}

// addTest is one running web UI with a fake board.
type addTest struct {
	t       *testing.T
	db      *sql.DB
	handler http.Handler
}

// newAddTest serves greenhouse and jsonld boards from client. The Workday
// client is the real one, for its slug rule.
func newAddTest(t *testing.T, client source.Source) addTest {
	db, _ := newTestDB(t)
	sources := map[string]source.Source{
		"greenhouse": client,
		"jsonld":     client,
		"workday":    source.NewWorkday(nil, 0, nil),
	}
	return addTest{t: t, db: db, handler: NewHandler(db, []string{testHost}, board.Reader{Sources: sources})}
}

// post sends a form as our own page does; header adds to it.
func (test addTest) post(path string, form url.Values, header map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	answer := httptest.NewRecorder()
	test.handler.ServeHTTP(answer, request)
	return answer
}

// startCheck sends form and returns the address of the check's page.
func (test addTest) startCheck(form url.Values) string {
	test.t.Helper()
	answer := test.post("/companies/checks", form, nil)
	checkPath := answer.Header().Get("Location")
	if answer.Code != http.StatusSeeOther || !strings.HasPrefix(checkPath, "/companies?check=") {
		test.t.Fatalf("status %d, Location %q; want 303 to the check; body:\n%s", answer.Code, checkPath, answer.Body)
	}
	return checkPath
}

// get returns the answer for path and its text as the reader sees it.
func (test addTest) get(path string) (*httptest.ResponseRecorder, string) {
	answer := httptest.NewRecorder()
	test.handler.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, path, nil))
	return answer, html.UnescapeString(answer.Body.String())
}

// waitForResult loads the page of a check until the check is done.
func (test addTest) waitForResult(checkPath string) string {
	test.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		answer, page := test.get(checkPath)
		if answer.Header().Get("Refresh") == "" {
			return page
		}
	}
	test.t.Fatal("the check did not end")
	return ""
}

// save presses the save button of a check.
func (test addTest) save(checkPath string) *httptest.ResponseRecorder {
	return test.post("/companies", url.Values{"check": {strings.TrimPrefix(checkPath, "/companies?check=")}}, nil)
}

func (test addTest) wantCompanies(want int) []store.Company {
	test.t.Helper()
	companies, err := store.ListCompanies(test.t.Context(), test.db)
	if err != nil {
		test.t.Fatal(err)
	}
	if len(companies) != want {
		test.t.Fatalf("%d companies in the list, want %d", len(companies), want)
	}
	return companies
}

func companyFormOf(ats, slug, name string) url.Values {
	return url.Values{"ats": {ats}, "slug": {slug}, "name": {name}}
}

func TestAddCompany_SavedOnlyAfterTheConfirmation(t *testing.T) {
	board := &fakeBoard{jobCount: 37}
	test := newAddTest(t, board)

	checkPath := test.startCheck(companyFormOf("greenhouse", " acme ", " Acme   Compute "))
	page := test.waitForResult(checkPath)
	wantTexts(t, page, "Add Acme Compute?", "greenhouse/acme: <strong>37 jobs</strong> found", ">Save</button>")
	test.wantCompanies(0)

	answer := test.save(checkPath)
	if answer.Code != http.StatusSeeOther || answer.Header().Get("Location") != "/companies#company-1" {
		t.Errorf("save: status %d, Location %q; want 303 to the new company", answer.Code, answer.Header().Get("Location"))
	}
	saved := test.wantCompanies(1)[0]
	if saved.Name != "Acme Compute" || saved.ATS != "greenhouse" || saved.Slug != "acme" || !saved.Active {
		t.Errorf("saved = %+v, want Acme Compute, greenhouse/acme, active", saved)
	}
	if reads := board.reads.Load(); reads != 1 {
		t.Errorf("the board was read %d times, want once", reads)
	}

	// The second click of a double click on "Save" is no failure.
	if again := test.save(checkPath); again.Code != http.StatusSeeOther {
		t.Errorf("save again: status %d, want 303", again.Code)
	}
	test.wantCompanies(1)
}

func TestAddCompany_AddedElsewhereAfterTheCheck(t *testing.T) {
	test := newAddTest(t, &fakeBoard{})
	checkPath := test.startCheck(companyFormOf("greenhouse", "acme", "Acme"))
	test.waitForResult(checkPath)
	mustExec(t, test.db, `INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme from the command', 'greenhouse', 'acme')`)

	answer := test.save(checkPath)

	if answer.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", answer.Code)
	}
	wantTexts(t, answer.Body.String(), "greenhouse/acme is already in the list: Acme from the command")
	test.wantCompanies(1)
}

// pacedBoard sends one request per read, as a real client does.
type pacedBoard struct {
	fakeBoard
	requestTimes []time.Time
}

func (board *pacedBoard) Fetch(ctx context.Context, _ string) ([]source.Job, error) {
	if err := source.WaitBeforeRequest(ctx); err != nil {
		return nil, err
	}
	board.requestTimes = append(board.requestTimes, time.Now())
	return nil, nil
}

// The pause of the poll also holds between two checks.
func TestAddCompany_PausesBetweenTwoChecks(t *testing.T) {
	const requestDelay = 300 * time.Millisecond
	paced := &pacedBoard{}
	test := newAddTest(t, paced)
	test.handler = NewHandler(test.db, []string{testHost}, board.Reader{
		Sources: map[string]source.Source{"greenhouse": paced},
		Pacer:   source.NewRequestPacer(requestDelay),
	})

	for _, slug := range []string{"acme", "other"} {
		test.waitForResult(test.startCheck(companyFormOf("greenhouse", slug, "Acme")))
	}

	if len(paced.requestTimes) != 2 {
		t.Fatalf("%d requests, want 2", len(paced.requestTimes))
	}
	if gap := paced.requestTimes[1].Sub(paced.requestTimes[0]); gap < requestDelay {
		t.Errorf("the two requests are %v apart, want at least %v", gap, requestDelay)
	}
}

func TestAddCompany_FormThatCannotBecomeACompanySendsNoRequest(t *testing.T) {
	tests := []struct {
		name        string
		form        url.Values
		wantStatus  int
		wantMessage string
	}{
		{"slug of the wrong form", companyFormOf("workday", "acme/AcmeCareers", "Acme"), http.StatusBadRequest, "want 3: tenant/wdN/site"},
		{"no slug", companyFormOf("greenhouse", " ", "Acme"), http.StatusBadRequest, "the slug is missing"},
		{"no name", companyFormOf("greenhouse", "acme", " "), http.StatusBadRequest, "the name is missing"},
		{"unknown board type", companyFormOf("custom", "acme", "Acme"), http.StatusBadRequest, `unknown board type "custom"`},
		{"name too long", companyFormOf("greenhouse", "acme", strings.Repeat("ä", maxCompanyFieldLength+1)), http.StatusBadRequest, "longer than 500 characters"},
		{"form too large", companyFormOf("greenhouse", "acme", strings.Repeat("a", maxFormBytes)), http.StatusBadRequest, "the form cannot be read"},
		{"already in the list", companyFormOf("greenhouse", "known", "Acme"), http.StatusConflict, "greenhouse/known is already in the list: Known Company"},
		{"in the list in another spelling of the host", companyFormOf("personio", "Known", "Acme"), http.StatusConflict, "personio/known is already in the list: Known Feed"},
		{"in the list, but off", companyFormOf("greenhouse", "off", "Acme"), http.StatusConflict, "already in the list: Off Company. It is off: switch it on below"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			board := &fakeBoard{}
			test := newAddTest(t, board)
			mustExec(t, test.db, `INSERT INTO companies (name, ats, ats_slug, active)
				VALUES ('Known Company', 'greenhouse', 'known', 1), ('Known Feed', 'personio', 'known', 1), ('Off Company', 'greenhouse', 'off', 0)`)

			answer := test.post("/companies/checks", tt.form, nil)

			if answer.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", answer.Code, tt.wantStatus)
			}
			wantTexts(t, html.UnescapeString(answer.Body.String()), tt.wantMessage)
			if reads := board.reads.Load(); reads != 0 {
				t.Errorf("the board was read %d times, want 0", reads)
			}
			test.wantCompanies(3)
		})
	}
}

func TestAddCompany_BoardThatCannotBeReadIsNotSaved(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantMessage string
	}{
		{"unknown slug", fmt.Errorf("status 404: %w", source.ErrNotFound), `greenhouse has no board "acme": check the board type and the slug`},
		{"429", fmt.Errorf("status 429: %w", source.ErrRateLimited), "asks for fewer requests: try again in some minutes"},
		{"no answer in time", context.DeadlineExceeded, "did not answer in time"},
		{"site is down", errors.New("status 503"), "the board cannot be read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			board := &fakeBoard{err: tt.err}
			test := newAddTest(t, board)

			checkPath := test.startCheck(companyFormOf("greenhouse", "acme", "Acme"))
			page := test.waitForResult(checkPath)

			wantTexts(t, page, "Not added: ", tt.wantMessage, tt.err.Error(), `value="acme"`) // the form keeps the slug, to correct it
			wantNoTexts(t, page, ">Save</button>")
			if answer := test.save(checkPath); answer.Code != http.StatusConflict {
				t.Errorf("save: status %d, want 409", answer.Code)
			}
			test.wantCompanies(0)
			if reads := board.reads.Load(); reads != 1 {
				t.Errorf("the board was read %d times, want once", reads)
			}
		})
	}
}

func TestAddCompany_SecondClickStartsNothingNew(t *testing.T) {
	board := &fakeBoard{jobCount: 1, mayAnswer: make(chan struct{})}
	test := newAddTest(t, board)
	form := companyFormOf("greenhouse", "acme", "Acme")

	checkPath := test.startCheck(form)
	answer, page := test.get(checkPath)
	wantTexts(t, page, "Checking greenhouse/acme")
	if answer.Header().Get("Refresh") == "" {
		t.Error("the page of a running check does not reload itself")
	}
	if second := test.startCheck(form); second != checkPath {
		t.Errorf("a second click while the check runs: %s, want the first check %s", second, checkPath)
	}
	if answer := test.save(checkPath); answer.Code != http.StatusConflict {
		t.Errorf("save while the check runs: status %d, want 409", answer.Code)
	}
	other := test.post("/companies/checks", companyFormOf("greenhouse", "other", "Other"), nil)
	if other.Code != http.StatusConflict {
		t.Errorf("another board while the check runs: status %d, want 409", other.Code)
	}
	wantTexts(t, other.Body.String(), "another board is being checked right now")

	close(board.mayAnswer)
	wantTexts(t, test.waitForResult(checkPath), "<strong>1 job</strong> found")
	if reads := board.reads.Load(); reads != 1 {
		t.Errorf("the board was read %d times, want once", reads)
	}
	test.wantCompanies(0)
}

// The second click can come right after a fast check. Later the same form is
// a new try, and the old page can save nothing more.
func TestBoardChecker_LaterTryIsANewCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := &fakeBoard{}
		checker := &boardChecker{reader: board.Reader{Sources: map[string]source.Source{"greenhouse": fake}}}
		form := companyForm{ATS: "greenhouse", Slug: "acme", Name: "Acme"}
		firstID, err := checker.start(form)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if clickedID, err := checker.start(form); err != nil || clickedID != firstID {
			t.Errorf("a second click right after the check: %q, %v; want the first check", clickedID, err)
		}
		time.Sleep(doubleClickWindow)

		secondID, err := checker.start(form)

		if err != nil || secondID == firstID {
			t.Errorf("start = %q, %v; want a new check", secondID, err)
		}
		if _, ok := checker.find(firstID); ok {
			t.Error("the first check is still known")
		}
		synctest.Wait()
		if reads := fake.reads.Load(); reads != 2 {
			t.Errorf("the board was read %d times, want 2", reads)
		}
	})
}

// crashingBoard is a client with a bug.
type crashingBoard struct{ fakeBoard }

func (*crashingBoard) Fetch(context.Context, string) ([]source.Job, error) { panic("made-up bug") }

func TestAddCompany_CrashOfAClientIsAFailedCheck(t *testing.T) {
	test := newAddTest(t, &crashingBoard{})
	page := test.waitForResult(test.startCheck(companyFormOf("greenhouse", "acme", "Acme")))
	wantTexts(t, page, "Not added: the board cannot be read", "the client of greenhouse crashed: made-up bug")
}

func TestAddCompany_UnknownCheckSavesNothing(t *testing.T) {
	test := newAddTest(t, &fakeBoard{})
	answer := test.save("/companies?check=abc")
	if answer.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", answer.Code)
	}
	wantTexts(t, answer.Body.String(), "this check is gone")
	_, page := test.get("/companies?check=abc")
	wantTexts(t, page, "this check is gone")
	test.wantCompanies(0)
}

// A wrong list page is no error, so the page warns, as `company add` does.
func TestAddCompany_JSONLDListWithoutJobPagesIsAWarning(t *testing.T) {
	const listURL = "https://jobs.example.com/careers"
	tests := []struct {
		name    string
		jobURLs []string
		want    string
	}{
		{"job pages", []string{listURL + "/1", listURL + "/2"}, "<strong>2 jobs</strong> found, the first: " + listURL + "/1"},
		{"no URL", nil, "If the company has open jobs, this is the wrong page"},
		{"only its own page", []string{listURL}, "The list names only its own page"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := newAddTest(t, &fakeSitemap{jobURLs: tt.jobURLs})
			page := test.waitForResult(test.startCheck(companyFormOf("jsonld", listURL, "Example")))
			wantTexts(t, page, tt.want, ">Save</button>")
			if isWarned := strings.Contains(page, "wrong page"); isWarned != (len(tt.jobURLs) < 2) {
				t.Errorf("the page warns = %t", isWarned)
			}
		})
	}
}

func TestAddCompany_HostileTextIsEscaped(t *testing.T) {
	const script = `<script>alert(1)</script>`
	test := newAddTest(t, &fakeBoard{err: errors.New("the site says " + script)})
	checkPath := test.startCheck(companyFormOf("greenhouse", `"`+script, script))
	test.waitForResult(checkPath)

	answer, _ := test.get(checkPath)

	wantNoTexts(t, answer.Body.String(), "<script")
	wantTexts(t, answer.Body.String(), "the site says &lt;script&gt;", `name="slug" value="&#34;&lt;script&gt;`)
}

func TestAddCompany_RequestFromAnotherSiteIsRefused(t *testing.T) {
	anotherSite := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	board := &fakeBoard{}
	test := newAddTest(t, board)
	if answer := test.post("/companies/checks", companyFormOf("greenhouse", "acme", "Acme"), anotherSite); answer.Code != http.StatusForbidden {
		t.Errorf("check: status = %d, want 403", answer.Code)
	}
	if reads := board.reads.Load(); reads != 0 {
		t.Errorf("the board was read %d times, want 0", reads)
	}

	checkPath := test.startCheck(companyFormOf("greenhouse", "acme", "Acme"))
	test.waitForResult(checkPath)
	checkID := strings.TrimPrefix(checkPath, "/companies?check=")
	if answer := test.post("/companies", url.Values{"check": {checkID}}, anotherSite); answer.Code != http.StatusForbidden {
		t.Errorf("save: status = %d, want 403", answer.Code)
	}
	test.wantCompanies(0)
}
