package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The client must be a Source and a DetailFetcher (the detail stage of #9).
var (
	_ Source        = (*SmartRecruiters)(nil)
	_ DetailFetcher = (*SmartRecruiters)(nil)
)

// jobPageTest is the fixed job page host of every fake client, so expected
// job URLs are exact strings.
const jobPageTest = "https://jobs.example.test"

// srRequest is one request a fake host saw.
type srRequest struct {
	requestURI string // path and query as sent, still escaped
	path       string // decoded path
	query      url.Values
	agent      string
}

// srLog records the requests of one fake host.
type srLog struct {
	mu   sync.Mutex
	reqs []srRequest
}

// wrap records the request, then answers with h.
func (l *srLog) wrap(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.reqs = append(l.reqs, srRequest{r.RequestURI, r.URL.Path, r.URL.Query(), r.UserAgent()})
		l.mu.Unlock()
		h(w, r)
	}
}

func (l *srLog) all() []srRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.reqs)
}

func (l *srLog) count() int { return len(l.all()) }

// offsets returns the offset query value of each request, in order.
func (l *srLog) offsets() []string {
	var out []string
	for _, r := range l.all() {
		out = append(out, r.query.Get("offset"))
	}
	return out
}

// checkAgents fails the test unless every request carried the project's
// User-Agent.
func (l *srLog) checkAgents(t *testing.T, host string) {
	t.Helper()
	for _, r := range l.all() {
		if r.agent != userAgent {
			t.Errorf("%s: User-Agent = %q, want %q", host, r.agent, userAgent)
		}
	}
}

// fakeSR is a SmartRecruiters client whose two hosts (API and careers page)
// are separate local servers, plus what each server saw.
type fakeSR struct {
	*SmartRecruiters
	api, careers       *srLog
	apiSrv, careersSrv *httptest.Server
}

// newFakeSR starts both servers. A nil api handler answers an empty board; a
// nil careers handler answers 200 (the board exists).
func newFakeSR(t *testing.T, api, careers http.HandlerFunc) *fakeSR {
	t.Helper()
	if api == nil {
		api = srServe(srPage(0, 100, 0))
	}
	if careers == nil {
		careers = srStatus(http.StatusOK)
	}
	f := &fakeSR{api: new(srLog), careers: new(srLog)}
	f.apiSrv = httptest.NewServer(f.api.wrap(api))
	t.Cleanup(f.apiSrv.Close)
	f.careersSrv = httptest.NewServer(f.careers.wrap(careers))
	t.Cleanup(f.careersSrv.Close)

	f.SmartRecruiters = NewSmartRecruiters(f.apiSrv.Client(), DefaultMaxBodyBytes)
	f.apiURL = f.apiSrv.URL
	f.careersURL = f.careersSrv.URL
	f.jobPageURL = jobPageTest
	return f
}

// srServe answers 200 with the given JSON text.
func srServe(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}
}

// srServeFile answers 200 with a fixture file.
func srServeFile(t *testing.T, path string) http.HandlerFunc {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return srServe(string(body))
}

// srStatus answers with a bare status code.
func srStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

// srItem is one list item with only what the client needs.
func srItem(id string) string {
	return fmt.Sprintf(`{"id":%q,"name":"Job %s","company":{"identifier":"Acme"},`+
		`"location":{"fullLocation":"Berlin, Germany"},"visibility":"PUBLIC"}`, id, id)
}

// srPage is one list page; items are already JSON.
func srPage(offset, limit, total int, items ...string) string {
	return fmt.Sprintf(`{"offset":%d,"limit":%d,"totalFound":%d,"content":[%s]}`,
		offset, limit, total, strings.Join(items, ","))
}

// srIDs returns ids "j000"..: n of them starting at number from.
func srIDs(from, n int) []string {
	var out []string
	for i := from; i < from+n; i++ {
		out = append(out, fmt.Sprintf("j%03d", i))
	}
	return out
}

func srItems(ids []string) []string {
	var out []string
	for _, id := range ids {
		out = append(out, srItem(id))
	}
	return out
}

// srBoard is a fake board of n jobs j000..: it answers every request by its
// offset and limit query, like the real API (limit is capped at 100).
func srBoard(n int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		limit = min(limit, 100)
		end := min(offset+limit, n)
		var items []string
		if offset < end {
			items = srItems(srIDs(offset, end-offset))
		}
		w.Write([]byte(srPage(offset, limit, n, items...)))
	}
}

// srScript answers each offset with its own page body; an offset not in the
// map is a test failure.
func srScript(t *testing.T, pages map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Query().Get("offset")]
		if !ok {
			t.Errorf("unexpected list request %s", r.RequestURI)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Write([]byte(body))
	}
}

func srJobIDs(jobs []Job) []string {
	var out []string
	for _, j := range jobs {
		out = append(out, j.SourceJobID)
	}
	return out
}

// srNoDuplicates fails the test if one id appears twice.
func srNoDuplicates(t *testing.T, jobs []Job) {
	t.Helper()
	seen := map[string]bool{}
	for _, j := range jobs {
		if seen[j.SourceJobID] {
			t.Errorf("job id %s returned twice", j.SourceJobID)
		}
		seen[j.SourceJobID] = true
	}
}

func TestSmartRecruitersName(t *testing.T) {
	// Must match companies.ats in the database and the key in initSources.
	if got := NewSmartRecruiters(nil, 0).Name(); got != "smartrecruiters" {
		t.Errorf("Name() = %q, want %q", got, "smartrecruiters")
	}
}

func TestNewSmartRecruiters_Defaults(t *testing.T) {
	s := NewSmartRecruiters(nil, 0)
	if want := "https://api.smartrecruiters.com"; s.apiURL != want {
		t.Errorf("apiURL = %q, want %q", s.apiURL, want)
	}
	if want := "https://careers.smartrecruiters.com"; s.careersURL != want {
		t.Errorf("careersURL = %q, want %q", s.careersURL, want)
	}
	if want := "https://jobs.smartrecruiters.com"; s.jobPageURL != want {
		t.Errorf("jobPageURL = %q, want %q", s.jobPageURL, want)
	}
	if s.pageSize != 100 {
		t.Errorf("pageSize = %d, want 100 (the most the API gives)", s.pageSize)
	}
}

// ---------------------------------------------------------------------------
// Happy path: hand-written fixture (5 jobs), so every expected value is known.
// ---------------------------------------------------------------------------

func TestSmartRecruitersFetch_ParsesJobs(t *testing.T) {
	f := newFakeSR(t, srServeFile(t, "testdata/smartrecruiters_small.json"), nil)

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 5 {
		t.Fatalf("got %d jobs, want 5", len(jobs))
	}

	// Job 1: untrimmed title and department, "Prague, Prague, Czechia" with a
	// repeat, remote, millisecond timestamp.
	j := jobs[0]
	if j.SourceJobID != "1001" {
		t.Errorf("SourceJobID = %q", j.SourceJobID)
	}
	if j.Title != "GPU Platform Engineer" {
		t.Errorf("Title = %q, want it trimmed", j.Title)
	}
	// company.identifier is "AcmeCorp": the job page uses it, not the slug.
	if want := jobPageTest + "/AcmeCorp/1001"; j.URL != want {
		t.Errorf("URL = %q, want %q", j.URL, want)
	}
	if want := []string{"Prague, Czechia"}; !slices.Equal(j.Offices, want) {
		t.Errorf("Offices = %q, want %q", j.Offices, want)
	}
	if want := "Prague, Czechia; Remote"; j.Location != want {
		t.Errorf("Location = %q, want %q", j.Location, want)
	}
	if want := []string{"Platform", "Engineering"}; !slices.Equal(j.Departments, want) {
		t.Errorf("Departments = %q, want %q", j.Departments, want)
	}
	if j.EmploymentType != "Full-time" {
		t.Errorf("EmploymentType = %q", j.EmploymentType)
	}
	if want := "2026-11-27T14:49:33Z"; j.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q (UTC seconds, milliseconds dropped)", j.PostedAt, want)
	}
	if j.Hidden {
		t.Error("Hidden = true for visibility PUBLIC")
	}

	// Job 2: INTERNAL, empty company.identifier (slug is used), dirty
	// "., , Cyprus", hybrid, department == function, no employment type,
	// unparsable date.
	h := jobs[1]
	if !h.Hidden {
		t.Error("job 2: Hidden = false for visibility INTERNAL")
	}
	if want := jobPageTest + "/acme/1002"; h.URL != want {
		t.Errorf("job 2 URL = %q, want %q (slug when identifier is empty)", h.URL, want)
	}
	if want := []string{"Cyprus"}; !slices.Equal(h.Offices, want) {
		t.Errorf("job 2 Offices = %q, want %q", h.Offices, want)
	}
	if want := "Cyprus; Hybrid"; h.Location != want {
		t.Errorf("job 2 Location = %q, want %q", h.Location, want)
	}
	if want := []string{"Engineering"}; !slices.Equal(h.Departments, want) {
		t.Errorf("job 2 Departments = %q, want %q (no repeats)", h.Departments, want)
	}
	if h.EmploymentType != "" {
		t.Errorf("job 2 EmploymentType = %q, want empty", h.EmploymentType)
	}
	if h.PostedAt != "" {
		t.Errorf("job 2 PostedAt = %q, want empty for an unparsable date", h.PostedAt)
	}

	// Job 3: empty fullLocation, so city, region, upper-cased country code;
	// remote and hybrid; empty department label is dropped.
	e := jobs[2]
	if want := []string{"Berlin, DE"}; !slices.Equal(e.Offices, want) {
		t.Errorf("job 3 Offices = %q, want %q", e.Offices, want)
	}
	if want := "Berlin, DE; Remote; Hybrid"; e.Location != want {
		t.Errorf("job 3 Location = %q, want %q", e.Location, want)
	}
	if want := []string{"Operations"}; !slices.Equal(e.Departments, want) {
		t.Errorf("job 3 Departments = %q, want %q", e.Departments, want)
	}
	if e.EmploymentType != "Contract" {
		t.Errorf("job 3 EmploymentType = %q", e.EmploymentType)
	}
	if e.PostedAt != "" {
		t.Errorf("job 3 PostedAt = %q, want empty when releasedDate is missing", e.PostedAt)
	}

	// Job 4: no place at all, only remote.
	r := jobs[3]
	if len(r.Offices) != 0 {
		t.Errorf("job 4 Offices = %q, want none", r.Offices)
	}
	if r.Location != "Remote" {
		t.Errorf("job 4 Location = %q, want %q", r.Location, "Remote")
	}
	if len(r.Departments) != 0 {
		t.Errorf("job 4 Departments = %q, want none", r.Departments)
	}
	if want := "2026-11-20T08:00:00Z"; r.PostedAt != want {
		t.Errorf("job 4 PostedAt = %q, want %q", r.PostedAt, want)
	}

	// Job 5: the place already says "Remote" (any case), so only " Hybrid"
	// is added.
	x := jobs[4]
	if want := []string{"Europe, Remote Hub"}; !slices.Equal(x.Offices, want) {
		t.Errorf("job 5 Offices = %q, want %q", x.Offices, want)
	}
	if want := "Europe, Remote Hub; Hybrid"; x.Location != want {
		t.Errorf("job 5 Location = %q, want %q", x.Location, want)
	}

	// The list has no text: the detail stage fills it.
	for i, j := range jobs {
		if j.Description != "" {
			t.Errorf("job %d Description = %q, want empty after Fetch", i+1, j.Description)
		}
	}

	// One page, no careers check for a board with jobs.
	if n := f.api.count(); n != 1 {
		t.Errorf("%d list requests, want 1", n)
	}
	if n := f.careers.count(); n != 0 {
		t.Errorf("%d careers requests, want 0 for a board with jobs", n)
	}
}

// location builds a list page of one job with the given "location" JSON.
func onePostingWith(extra string) string {
	return `{"offset":0,"limit":100,"totalFound":1,"content":[{"id":"7","name":"T",` +
		`"company":{"identifier":"Acme"},"visibility":"PUBLIC"` + extra + `}]}`
}

func TestSmartRecruitersFetch_Location(t *testing.T) {
	tests := []struct {
		name        string
		location    string // JSON value of "location"
		wantOffices []string
		wantLoc     string
	}{
		{name: "repeat dropped", location: `{"fullLocation":"Prague, Prague, Czechia"}`,
			wantOffices: []string{"Prague, Czechia"}, wantLoc: "Prague, Czechia"},
		{name: "empty parts dropped", location: `{"fullLocation":"Serbia, , Cyprus"}`,
			wantOffices: []string{"Serbia, Cyprus"}, wantLoc: "Serbia, Cyprus"},
		{name: "lone dot and empty part", location: `{"fullLocation":"., , Cyprus"}`,
			wantOffices: []string{"Cyprus"}, wantLoc: "Cyprus"},
		{name: "only commas", location: `{"fullLocation":",, , Poland"}`,
			wantOffices: []string{"Poland"}, wantLoc: "Poland"},
		{name: "spaces trimmed", location: `{"fullLocation":"  Lyon ,  France  "}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France"},
		{name: "trailing comma", location: `{"fullLocation":"Lyon, France,"}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France"},
		{name: "fullLocation nothing left, fallback to city region country", location: `{"fullLocation":".,  ,","city":"Berlin","region":"BE","country":"de"}`,
			wantOffices: []string{"Berlin, BE, DE"}, wantLoc: "Berlin, BE, DE"},
		{name: "fallback with empty region", location: `{"fullLocation":"","city":"Berlin","region":"","country":"de"}`,
			wantOffices: []string{"Berlin, DE"}, wantLoc: "Berlin, DE"},
		{name: "fallback with lone dot city", location: `{"fullLocation":"","city":".","country":"cy"}`,
			wantOffices: []string{"CY"}, wantLoc: "CY"},
		{name: "fallback without fullLocation key", location: `{"city":"Lyon","country":"fr"}`,
			wantOffices: []string{"Lyon, FR"}, wantLoc: "Lyon, FR"},
		{name: "remote only", location: `{"remote":true}`, wantLoc: "Remote"},
		{name: "remote with empty strings", location: `{"fullLocation":"","city":"","country":"","remote":true}`, wantLoc: "Remote"},
		{name: "remote suffix", location: `{"fullLocation":"Lyon, France","remote":true}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France; Remote"},
		{name: "hybrid suffix", location: `{"fullLocation":"Lyon, France","hybrid":true}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France; Hybrid"},
		{name: "remote then hybrid", location: `{"fullLocation":"Lyon, France","remote":true,"hybrid":true}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France; Remote; Hybrid"},
		{name: "remote already in the place, any case", location: `{"fullLocation":"France (REMOTE)","remote":true}`,
			wantOffices: []string{"France (REMOTE)"}, wantLoc: "France (REMOTE)"},
		{name: "hybrid already in the place, any case", location: `{"fullLocation":"Lyon, hybrid hub","hybrid":true,"remote":true}`,
			wantOffices: []string{"Lyon, hybrid hub"}, wantLoc: "Lyon, hybrid hub; Remote"},
		{name: "no suffix when flags are false", location: `{"fullLocation":"Lyon, France","remote":false,"hybrid":false}`,
			wantOffices: []string{"Lyon, France"}, wantLoc: "Lyon, France"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, srServe(onePostingWith(`,"location":`+tc.location)), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			if !slices.Equal(jobs[0].Offices, tc.wantOffices) {
				t.Errorf("Offices = %q, want %q", jobs[0].Offices, tc.wantOffices)
			}
			if jobs[0].Location != tc.wantLoc {
				t.Errorf("Location = %q, want %q", jobs[0].Location, tc.wantLoc)
			}
		})
	}
}

// A posting with no "location" object at all has no offices and no place.
func TestSmartRecruitersFetch_NoLocationObject(t *testing.T) {
	f := newFakeSR(t, srServe(onePostingWith("")), nil)
	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%d err=%v, want 1 job and no error", len(jobs), err)
	}
	if len(jobs[0].Offices) != 0 {
		t.Errorf("Offices = %q, want none", jobs[0].Offices)
	}
	if jobs[0].Location != "" {
		t.Errorf("Location = %q, want empty", jobs[0].Location)
	}
}

func TestSmartRecruitersFetch_PostedAt(t *testing.T) {
	tests := []struct {
		name string
		date string // JSON value of releasedDate
		want string
	}{
		{name: "milliseconds", date: `"2026-11-27T14:49:33.288Z"`, want: "2026-11-27T14:49:33Z"},
		{name: "no fraction", date: `"2026-11-27T14:49:33Z"`, want: "2026-11-27T14:49:33Z"},
		{name: "offset is converted", date: `"2026-11-27T14:49:33+02:00"`, want: "2026-11-27T12:49:33Z"},
		{name: "unparsable", date: `"yesterday"`, want: ""},
		{name: "empty", date: `""`, want: ""},
		{name: "null", date: `null`, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, srServe(onePostingWith(`,"releasedDate":`+tc.date)), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil || len(jobs) != 1 {
				t.Fatalf("jobs=%d err=%v, want 1 job and no error", len(jobs), err)
			}
			if jobs[0].PostedAt != tc.want {
				t.Errorf("PostedAt = %q, want %q", jobs[0].PostedAt, tc.want)
			}
		})
	}
	// A missing key is the "empty" case too.
	f := newFakeSR(t, srServe(onePostingWith("")), nil)
	if jobs, err := f.Fetch(context.Background(), "acme"); err != nil || len(jobs) != 1 || jobs[0].PostedAt != "" {
		t.Errorf("missing releasedDate: jobs=%v err=%v, want PostedAt empty", jobs, err)
	}
}

func TestSmartRecruitersFetch_HiddenAndDepartments(t *testing.T) {
	hidden := map[string]bool{"PUBLIC": false, "INTERNAL": true, "PRIVATE": true, "internal": true}
	for vis, want := range hidden {
		t.Run("visibility "+vis, func(t *testing.T) {
			body := `{"totalFound":1,"content":[{"id":"7","name":"T","company":{"identifier":"Acme"},"visibility":"` + vis + `"}]}`
			f := newFakeSR(t, srServe(body), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil || len(jobs) != 1 {
				t.Fatalf("jobs=%d err=%v, want 1 job and no error", len(jobs), err)
			}
			if jobs[0].Hidden != want {
				t.Errorf("Hidden = %v, want %v", jobs[0].Hidden, want)
			}
		})
	}

	deps := []struct {
		name, extra string
		want        []string
	}{
		{"both", `,"department":{"label":"Platform"},"function":{"label":"Engineering"}`, []string{"Platform", "Engineering"}},
		{"same label twice", `,"department":{"label":"Engineering"},"function":{"label":"Engineering"}`, []string{"Engineering"}},
		{"blank labels", `,"department":{"label":"  "},"function":{"label":""}`, nil},
		{"only function", `,"function":{"label":" Sales "}`, []string{"Sales"}},
	}
	for _, tc := range deps {
		t.Run("departments "+tc.name, func(t *testing.T) {
			f := newFakeSR(t, srServe(onePostingWith(tc.extra)), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil || len(jobs) != 1 {
				t.Fatalf("jobs=%d err=%v, want 1 job and no error", len(jobs), err)
			}
			if !slices.Equal(jobs[0].Departments, tc.want) {
				t.Errorf("Departments = %q, want %q", jobs[0].Departments, tc.want)
			}
		})
	}
}

func TestSmartRecruitersFetch_RequestURL(t *testing.T) {
	f := newFakeSR(t, srServe(srPage(0, 100, 1, srItem("1"))), nil)
	if _, err := f.Fetch(context.Background(), "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	reqs := f.api.all()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	if got, want := reqs[0].path, "/v1/companies/acme/postings"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if got := reqs[0].query.Get("limit"); got != "100" {
		t.Errorf("limit = %q, want 100", got)
	}
	if got := reqs[0].query.Get("offset"); got != "0" {
		t.Errorf("offset = %q, want 0", got)
	}
	f.api.checkAgents(t, "api")
}

// A slug that needs escaping is escaped in the path: it must not change the
// path or add a query.
func TestSmartRecruitersFetch_SlugIsEscaped(t *testing.T) {
	for slug, esc := range map[string]string{"a b": "a%20b", "a/b": "a%2Fb", "a?x=1": "a%3Fx=1"} {
		t.Run(slug, func(t *testing.T) {
			f := newFakeSR(t, srServe(srPage(0, 100, 1, srItem("1"))), nil)
			if _, err := f.Fetch(context.Background(), slug); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			reqs := f.api.all()
			if len(reqs) != 1 {
				t.Fatalf("%d requests, want 1", len(reqs))
			}
			if want := "/v1/companies/" + esc + "/postings?"; !strings.HasPrefix(reqs[0].requestURI, want) {
				t.Errorf("request URI = %q, want prefix %q", reqs[0].requestURI, want)
			}
		})
	}
	// The careers check and the detail request escape it too.
	f := newFakeSR(t, nil, nil)
	if _, err := f.Fetch(context.Background(), "a b"); err != nil {
		t.Fatalf("Fetch of an empty board: %v", err)
	}
	if reqs := f.careers.all(); len(reqs) != 1 || reqs[0].requestURI != "/a%20b" {
		t.Errorf("careers requests = %+v, want one for /a%%20b", reqs)
	}
	f = newFakeSR(t, srServe(`{"jobAd":{"sections":{"jobDescription":{"title":"T","text":"x"}}}}`), nil)
	if _, err := f.FetchDetail(context.Background(), "a b", JobRef{SourceJobID: "9"}); err != nil {
		t.Fatalf("FetchDetail: %v", err)
	}
	if reqs := f.api.all(); len(reqs) != 1 || reqs[0].requestURI != "/v1/companies/a%20b/postings/9" {
		t.Errorf("detail requests = %+v, want one for /v1/companies/a%%20b/postings/9", reqs)
	}
}

// ---------------------------------------------------------------------------
// Paging.
// ---------------------------------------------------------------------------

// 250 jobs at 100 per page: offsets 0, 100, 200, and nothing more.
func TestSmartRecruitersFetch_Paging250(t *testing.T) {
	f := newFakeSR(t, srBoard(250), nil)

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 250 {
		t.Fatalf("got %d jobs, want 250", len(jobs))
	}
	if want := srIDs(0, 250); !slices.Equal(srJobIDs(jobs), want) {
		t.Errorf("ids are not j000..j249 once each, in order; got %v...", srJobIDs(jobs)[:min(5, len(jobs))])
	}
	if want := []string{"0", "100", "200"}; !slices.Equal(f.api.offsets(), want) {
		t.Errorf("list offsets = %v, want %v", f.api.offsets(), want)
	}
	for _, r := range f.api.all() {
		if got := r.query.Get("limit"); got != "100" {
			t.Errorf("limit = %q, want 100", got)
		}
	}
	if n := f.careers.count(); n != 0 {
		t.Errorf("%d careers requests, want 0", n)
	}
	f.api.checkAgents(t, "api")
}

func TestSmartRecruitersFetch_PagingSmallPageSize(t *testing.T) {
	tests := []struct {
		name        string
		total       int
		wantOffsets []string
	}{
		{name: "partial last page", total: 5, wantOffsets: []string{"0", "2", "4"}},
		// 4 jobs fill exactly two pages: offset 4 >= totalFound, so no third
		// (empty) request.
		{name: "exact multiple stops at totalFound", total: 4, wantOffsets: []string{"0", "2"}},
		{name: "fewer than one page", total: 1, wantOffsets: []string{"0"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, srBoard(tc.total), nil)
			f.pageSize = 2

			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if want := srIDs(0, tc.total); !slices.Equal(srJobIDs(jobs), want) {
				t.Errorf("ids = %v, want %v", srJobIDs(jobs), want)
			}
			if !slices.Equal(f.api.offsets(), tc.wantOffsets) {
				t.Errorf("offsets = %v, want %v", f.api.offsets(), tc.wantOffsets)
			}
			for _, r := range f.api.all() {
				if got := r.query.Get("limit"); got != "2" {
					t.Errorf("limit = %q, want 2", got)
				}
			}
			if n := f.careers.count(); n != 0 {
				t.Errorf("%d careers requests, want 0", n)
			}
		})
	}
}

// An empty page before the end of the list is a failure: returning the 2
// jobs read so far as a success would delist the other 8.
func TestSmartRecruitersFetch_EmptyPageBeforeTheEndIsAnError(t *testing.T) {
	f := newFakeSR(t, srScript(t, map[string]string{
		"0": srPage(0, 2, 10, srItems([]string{"a", "b"})...),
		"2": srPage(2, 2, 10), // empty, but 8 jobs are still missing
	}), nil)
	f.pageSize = 2

	jobs, err := f.Fetch(context.Background(), "acme")
	if err == nil {
		t.Fatalf("expected an error, got nil (jobs=%d)", len(jobs))
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", jobs)
	}
	if want := []string{"0", "2"}; !slices.Equal(f.api.offsets(), want) {
		t.Errorf("offsets = %v, want %v", f.api.offsets(), want)
	}
}

// A short page in the middle of the list is fine: the next request starts
// after the items received, not after the page size, and the fetch goes on
// until totalFound is reached.
func TestSmartRecruitersFetch_ShortPageBeforeTheEnd(t *testing.T) {
	f := newFakeSR(t, srScript(t, map[string]string{
		"0": srPage(0, 3, 5, srItems([]string{"a", "b"})...), // 2 items although the page size is 3
		"2": srPage(2, 3, 5, srItems([]string{"c", "d"})...),
		"4": srPage(4, 3, 5, srItems([]string{"e"})...),
	}), nil)
	f.pageSize = 3

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(srJobIDs(jobs), want) {
		t.Errorf("ids = %v, want %v", srJobIDs(jobs), want)
	}
	if want := []string{"0", "2", "4"}; !slices.Equal(f.api.offsets(), want) {
		t.Errorf("offsets = %v, want %v", f.api.offsets(), want)
	}
}

// totalFound moves while the board is read: a job was published or removed,
// which shifts items between pages, so a job that is still listed can be
// missing from the pages we read. The fetch fails (the next poll reads the
// board again) instead of returning a list that would delist that job.
func TestSmartRecruitersFetch_TotalFoundChangesIsAnError(t *testing.T) {
	tests := []struct {
		name        string
		pages       map[string]string
		wantOffsets []string
	}{
		{
			name: "grows",
			pages: map[string]string{
				"0": srPage(0, 2, 3, srItems([]string{"a", "b"})...),
				"2": srPage(2, 2, 5, srItems([]string{"c", "d"})...),
				"4": srPage(4, 2, 5, srItems([]string{"e"})...),
			},
			wantOffsets: []string{"0", "2"},
		},
		{
			// "a" was removed after page 1: "c" moved to page 1 and is in
			// neither page we read.
			name: "shrinks",
			pages: map[string]string{
				"0": srPage(0, 2, 5, srItems([]string{"a", "b"})...),
				"2": srPage(2, 2, 4, srItems([]string{"d", "e"})...),
			},
			wantOffsets: []string{"0", "2"},
		},
		{
			name: "shift and growth together",
			pages: map[string]string{
				"0": srPage(0, 2, 3, srItems([]string{"a", "b"})...),
				"2": srPage(2, 2, 4, srItems([]string{"b", "c"})...),
			},
			wantOffsets: []string{"0", "2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, srScript(t, tc.pages), nil)
			f.pageSize = 2

			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (ids %v)", srJobIDs(jobs))
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", srJobIDs(jobs))
			}
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrRateLimited) {
				t.Errorf("err = %v, want a plain error", err)
			}
			if !slices.Equal(f.api.offsets(), tc.wantOffsets) {
				t.Errorf("offsets = %v, want %v (stop at the first page that differs)", f.api.offsets(), tc.wantOffsets)
			}
			if n := f.careers.count(); n != 0 {
				t.Errorf("%d careers requests, want 0", n)
			}
		})
	}
}

// One job removed and one published during the read: totalFound stays the
// same, but an item appears on two pages. No id is returned twice.
func TestSmartRecruitersFetch_RepeatedIDAcrossPages(t *testing.T) {
	f := newFakeSR(t, srScript(t, map[string]string{
		"0": srPage(0, 2, 4, srItems([]string{"a", "b"})...),
		"2": srPage(2, 2, 4, srItems([]string{"b", "c"})...),
	}), nil)
	f.pageSize = 2

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	srNoDuplicates(t, jobs)
	if want := []string{"a", "b", "c"}; !slices.Equal(srJobIDs(jobs), want) {
		t.Errorf("ids = %v, want %v", srJobIDs(jobs), want)
	}
}

// A server that always sends a full page of new jobs and a larger totalFound
// would page forever. The client must give up with an error after a bounded
// number of requests (and must not return a half board).
func TestSmartRecruitersFetch_EndlessBoardIsAnError(t *testing.T) {
	f := newFakeSR(t, func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		w.Write([]byte(srPage(offset, limit, offset+limit+1000, srItems(srIDs(offset, limit))...)))
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs, err := f.Fetch(ctx, "acme")
	if err == nil {
		t.Fatalf("expected an error for an endless board, got nil (jobs=%d)", len(jobs))
	}
	if ctx.Err() != nil {
		t.Errorf("Fetch only ended with the test timeout; it must stop by itself (err: %v)", err)
	}
	if jobs != nil {
		t.Errorf("jobs = %d, want nil", len(jobs))
	}
	if n := f.api.count(); n > 2000 {
		t.Errorf("%d list requests, want a bounded number (<= 2000)", n)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrRateLimited) {
		t.Errorf("err = %v, want a plain error", err)
	}
}

// ---------------------------------------------------------------------------
// Errors: (nil, err) on any failure; 404 / 429 carry the sentinel errors.
// ---------------------------------------------------------------------------

func TestSmartRecruitersFetch_Errors(t *testing.T) {
	good := srPage(0, 2, 4, srItems([]string{"a", "b"})...)
	// The second page is bigger than the first, so a limit of len(good)
	// lets page 1 through and stops page 2.
	big := srPage(2, 2, 4, srItems([]string{"c", "d"})...) + strings.Repeat(" ", 200)

	// onPage returns a handler that serves a good first page and h for the
	// page at offset 2; failFirst makes h answer the first page too.
	onPage := func(h http.HandlerFunc, failFirst bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("offset") == "0" && !failFirst {
				w.Write([]byte(good))
				return
			}
			h(w, r)
		}
	}
	tests := []struct {
		name         string
		handler      http.HandlerFunc
		maxBody      int64 // 0: default
		wantNotFound bool
		wantLimited  bool
		wantRequests int
	}{
		{name: "500 on page 1", handler: onPage(srStatus(500), true), wantRequests: 1},
		{name: "500 on page 2", handler: onPage(srStatus(500), false), wantRequests: 2},
		{name: "429 on page 1", handler: onPage(srStatus(429), true), wantLimited: true, wantRequests: 1},
		{name: "429 on page 2", handler: onPage(srStatus(429), false), wantLimited: true, wantRequests: 2},
		{name: "404 on page 1", handler: onPage(srStatus(404), true), wantNotFound: true, wantRequests: 1},
		{name: "404 on page 2", handler: onPage(srStatus(404), false), wantNotFound: true, wantRequests: 2},
		{name: "bad json on page 1", handler: onPage(srServe(`{"content":[`), true), wantRequests: 1},
		{name: "bad json on page 2", handler: onPage(srServe(`{"content":[`), false), wantRequests: 2},
		{name: "html on page 2", handler: onPage(srServe(`<html>Please sign in</html>`), false), wantRequests: 2},
		{name: "body over the limit on page 2", handler: onPage(srServe(big), false), maxBody: int64(len(good)), wantRequests: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, tc.handler, nil)
			f.pageSize = 2
			if tc.maxBody > 0 {
				f.maxBodyBytes = tc.maxBody
			}

			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", srJobIDs(jobs))
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil (a half board must not be returned)", srJobIDs(jobs))
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
			if n := f.api.count(); n != tc.wantRequests {
				t.Errorf("%d list requests, want %d (no retry, nothing after the failure)", n, tc.wantRequests)
			}
			if n := f.careers.count(); n != 0 {
				t.Errorf("%d careers requests, want 0 for a failed list", n)
			}
		})
	}
}

// A body over the limit on the only page: complete JSON, one byte too long.
func TestSmartRecruitersFetch_BodyTooLarge(t *testing.T) {
	body := srPage(0, 100, 1, srItem("1"))
	f := newFakeSR(t, srServe(body), nil)
	f.maxBodyBytes = int64(len(body)) - 1

	jobs, err := f.Fetch(context.Background(), "acme")
	if err == nil {
		t.Fatalf("expected an error, got nil (jobs=%d)", len(jobs))
	}
	if !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v, want the size limit error", err)
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", jobs)
	}

	// The same body at exactly the limit is fine.
	f.maxBodyBytes = int64(len(body))
	if jobs, err := f.Fetch(context.Background(), "acme"); err != nil || len(jobs) != 1 {
		t.Errorf("at the limit: jobs=%d err=%v, want 1 job and no error", len(jobs), err)
	}
}

// A list item without a usable id could not be told apart in the database:
// the whole fetch fails, as in the Personio client.
func TestSmartRecruitersFetch_ItemWithoutID(t *testing.T) {
	bodies := map[string]string{
		"empty id":   srPage(0, 100, 2, srItem("1"), `{"id":"","name":"No id"}`),
		"blank id":   srPage(0, 100, 2, srItem("1"), `{"id":"   ","name":"Blank id"}`),
		"missing id": srPage(0, 100, 2, srItem("1"), `{"name":"Missing id"}`),
		"only item":  srPage(0, 100, 1, `{"id":" ","name":"X"}`),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			f := newFakeSR(t, srServe(body), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", srJobIDs(jobs))
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", srJobIDs(jobs))
			}
		})
	}
}

func TestSmartRecruitersFetch_CancelledContext(t *testing.T) {
	f := newFakeSR(t, srServe(srPage(0, 100, 1, srItem("1"))), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	jobs, err := f.Fetch(ctx, "acme")
	if err == nil {
		t.Fatal("expected an error for a cancelled context, got nil")
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", jobs)
	}
}

func TestSmartRecruitersFetch_ContextTimeout(t *testing.T) {
	f := newFakeSR(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	jobs, err := f.Fetch(ctx, "acme")
	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", jobs)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Fetch took %v; it should give up after ~50ms", elapsed)
	}
}

// The context ends between two pages: no half board.
func TestSmartRecruitersFetch_CancelledBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFakeSR(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			cancel() // the answer below is still delivered; the next request must fail
			w.Write([]byte(srPage(0, 2, 4, srItems([]string{"a", "b"})...)))
			return
		}
		w.Write([]byte(srPage(2, 2, 4, srItems([]string{"c", "d"})...)))
	}, nil)
	f.pageSize = 2

	jobs, err := f.Fetch(ctx, "acme")
	if err == nil {
		t.Fatalf("expected an error, got nil (jobs=%v)", srJobIDs(jobs))
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", srJobIDs(jobs))
	}
}

// ---------------------------------------------------------------------------
// Empty list: the API answers 200 with no jobs for a real empty board AND for
// an unknown one, so the careers page decides.
// ---------------------------------------------------------------------------

func TestSmartRecruitersFetch_EmptyBoard_CareersCheck(t *testing.T) {
	emptyList := srServe(`{"offset":0,"limit":100,"totalFound":0,"content":[]}`)
	tests := []struct {
		name         string
		careers      http.HandlerFunc
		wantOK       bool
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "200 is an empty board", careers: srStatus(200), wantOK: true},
		{name: "404 is not found", careers: srStatus(404), wantNotFound: true},
		{name: "429 is rate limited", careers: srStatus(429), wantLimited: true},
		{name: "500 is a plain error", careers: srStatus(500)},
		{name: "503 is a plain error", careers: srStatus(503)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, emptyList, tc.careers)

			jobs, err := f.Fetch(context.Background(), "acme")
			if tc.wantOK {
				if err != nil {
					t.Fatalf("empty board should not be an error, got: %v", err)
				}
				if jobs == nil || len(jobs) != 0 {
					t.Errorf("jobs = %#v, want an empty, non-nil slice", jobs)
				}
			} else {
				if err == nil {
					t.Fatalf("expected an error, got nil (jobs=%v)", jobs)
				}
				if jobs != nil {
					t.Errorf("jobs = %v, want nil on error", jobs)
				}
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
			if n := f.api.count(); n != 1 {
				t.Errorf("%d list requests, want 1", n)
			}
			creqs := f.careers.all()
			if len(creqs) != 1 {
				t.Fatalf("%d careers requests, want exactly 1", len(creqs))
			}
			if creqs[0].path != "/acme" {
				t.Errorf("careers path = %q, want %q", creqs[0].path, "/acme")
			}
			f.careers.checkAgents(t, "careers")
		})
	}
}

// Where the careers page redirects to tells an unknown board from a real
// one. Unknown boards go to the start page of the job pages host; a company
// with its own career site goes there. The redirect is never followed: the
// careers server sees one request and the redirect target none.
func TestSmartRecruitersFetch_EmptyBoard_Redirects(t *testing.T) {
	ownSite := &srLog{}
	ownSiteSrv := httptest.NewServer(ownSite.wrap(srStatus(200)))
	t.Cleanup(ownSiteSrv.Close)

	tests := []struct {
		name         string
		location     string // Location header; "" sends none
		wantNotFound bool
	}{
		{"start page with slash", jobPageTest + "/", true},
		{"start page without slash", jobPageTest, true},
		{"start page, host in capitals", strings.ToUpper(jobPageTest) + "/", true},
		{"no Location header", "", true},
		{"relative target", "/somewhere", true},
		{"the company's own career site", ownSiteSrv.URL + "/en", false},
		{"a page below the job pages host", jobPageTest + "/Acme", false},
	}
	for _, code := range []int{http.StatusFound, http.StatusMovedPermanently, http.StatusSeeOther} {
		for _, tc := range tests {
			t.Run(strconv.Itoa(code)+" "+tc.name, func(t *testing.T) {
				before := ownSite.count()
				f := newFakeSR(t, nil, func(w http.ResponseWriter, r *http.Request) {
					if tc.location != "" {
						w.Header().Set("Location", tc.location)
					}
					w.WriteHeader(code)
				})

				jobs, err := f.Fetch(context.Background(), "acme")
				if tc.wantNotFound {
					if !errors.Is(err, ErrNotFound) {
						t.Fatalf("err = %v, want ErrNotFound", err)
					}
					if jobs != nil {
						t.Errorf("jobs = %v, want nil", jobs)
					}
				} else {
					if err != nil {
						t.Fatalf("Fetch: %v, want an empty board (the board exists)", err)
					}
					if jobs == nil || len(jobs) != 0 {
						t.Errorf("jobs = %#v, want an empty, non-nil slice", jobs)
					}
				}
				if n := f.careers.count(); n != 1 {
					t.Errorf("%d careers requests, want exactly 1", n)
				}
				if n := ownSite.count() - before; n != 0 {
					t.Errorf("redirect target got %d requests, want 0 (redirects must not be followed)", n)
				}
			})
		}
	}
}

// The careers check belongs to an empty list only.
func TestSmartRecruitersFetch_NoCareersCheckWithJobs(t *testing.T) {
	f := newFakeSR(t, srServe(srPage(0, 100, 1, srItem("1"))), srStatus(500))
	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%d err=%v, want 1 job and no error", len(jobs), err)
	}
	if n := f.careers.count(); n != 0 {
		t.Errorf("%d careers requests, want 0", n)
	}
}

// totalFound 0 with an empty content is an empty list: one list request,
// one careers request.
func TestSmartRecruitersFetch_EmptyListShapes(t *testing.T) {
	// A real empty list: one list request, one careers request, empty board.
	for _, body := range []string{
		`{"offset":0,"limit":100,"totalFound":0,"content":[]}`,
		`{"totalFound":0,"content":[]}`,
	} {
		f := newFakeSR(t, srServe(body), nil)
		jobs, err := f.Fetch(context.Background(), "acme")
		if err != nil {
			t.Errorf("body %s: Fetch: %v", body, err)
			continue
		}
		if jobs == nil || len(jobs) != 0 {
			t.Errorf("body %s: jobs = %#v, want an empty, non-nil slice", body, jobs)
		}
		if f.api.count() != 1 || f.careers.count() != 1 {
			t.Errorf("body %s: %d list and %d careers requests, want 1 and 1", body, f.api.count(), f.careers.count())
		}
	}
}

// A 200 answer that is JSON but not a postings list must fail. Taken as an
// empty list, it would pass the careers check (the board exists) and every
// job of the company would be delisted.
func TestSmartRecruitersFetch_NotAPostingsList(t *testing.T) {
	bodies := map[string]string{
		"empty object":            `{}`,
		"error message":           `{"message":"temporarily unavailable"}`,
		"content missing":         `{"offset":0,"limit":100,"totalFound":0}`,
		"content null":            `{"offset":0,"limit":100,"totalFound":0,"content":null}`,
		"totalFound missing":      `{"offset":0,"limit":100,"content":[]}`,
		"empty page, total not 0": `{"offset":0,"limit":100,"totalFound":7,"content":[]}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			f := newFakeSR(t, srServe(body), nil) // careers page answers 200
			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%d)", len(jobs))
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", jobs)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("err is ErrNotFound, want a plain error (err: %v)", err)
			}
			if n := f.careers.count(); n != 0 {
				t.Errorf("%d careers requests, want 0", n)
			}
		})
	}
}

// A cancelled context during the careers check: error, nil slice.
func TestSmartRecruitersFetch_EmptyBoard_CareersTimeout(t *testing.T) {
	f := newFakeSR(t, nil, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	jobs, err := f.Fetch(ctx, "acme")
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if jobs != nil {
		t.Errorf("jobs = %v, want nil", jobs)
	}
	if errors.Is(err, ErrNotFound) {
		t.Errorf("err is ErrNotFound; a timeout says nothing about the board (err: %v)", err)
	}
}

// ---------------------------------------------------------------------------
// Real data: Gcore's board, recorded 2026-11-29 (15 jobs, totalFound 15, one
// custom field removed). Only things that must hold for every job, since
// values change when it is re-recorded. Some fullLocation values are dirty.
// ---------------------------------------------------------------------------

var emptyPart = regexp.MustCompile(`,\s*,`)

// checkCleanPlace fails the test if s has an empty part, a leading or
// trailing comma, or a lone ".".
func checkCleanPlace(t *testing.T, what, s string) {
	t.Helper()
	if s != strings.TrimSpace(s) {
		t.Errorf("%s = %q is not trimmed", what, s)
	}
	if emptyPart.MatchString(s) || strings.HasPrefix(s, ",") || strings.HasSuffix(s, ",") {
		t.Errorf("%s = %q has an empty part", what, s)
	}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' }) {
		if p := strings.TrimSpace(part); p == "" || p == "." {
			t.Errorf("%s = %q has the part %q", what, s, part)
		}
	}
}

func TestSmartRecruitersFetch_RealFixture(t *testing.T) {
	f := newFakeSR(t, srServeFile(t, "testdata/smartrecruiters_gcore.json"), nil)

	jobs, err := f.Fetch(context.Background(), "gcore")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 15 {
		t.Fatalf("got %d jobs, want 15", len(jobs))
	}
	srNoDuplicates(t, jobs)
	for i, j := range jobs {
		if j.SourceJobID == "" || j.Title == "" || j.URL == "" {
			t.Errorf("job %d has an empty required field: %+v", i, j)
		}
		if want := jobPageTest + "/Gcore/" + j.SourceJobID; j.URL != want {
			t.Errorf("job %d URL = %q, want %q", i, j.URL, want)
		}
		if j.Description != "" {
			t.Errorf("job %d Description = %q, want empty", i, j.Description)
		}
		if j.Title != strings.TrimSpace(j.Title) {
			t.Errorf("job %d title %q is not trimmed", i, j.Title)
		}
		if j.Hidden {
			t.Errorf("job %d is Hidden", i)
		}
		checkCleanPlace(t, fmt.Sprintf("job %d Location", i), j.Location)
		for _, o := range j.Offices {
			checkCleanPlace(t, fmt.Sprintf("job %d Offices", i), o)
		}
		if len(j.Offices) != 1 {
			t.Errorf("job %d Offices = %q, want one entry", i, j.Offices)
		}
	}

	// Known values from the recording.
	j := jobs[0] // "Serbia, , Cyprus", remote
	if j.SourceJobID != "744000164051009" || j.Title != "Middle DevOps/SRE Engineer" {
		t.Errorf("job 1 = %q / %q", j.SourceJobID, j.Title)
	}
	if want := []string{"Serbia, Cyprus"}; !slices.Equal(j.Offices, want) {
		t.Errorf("job 1 Offices = %q, want %q", j.Offices, want)
	}
	if want := "Serbia, Cyprus; Remote"; j.Location != want {
		t.Errorf("job 1 Location = %q, want %q", j.Location, want)
	}
	if want := []string{"Edge Cloud Operations (AI)", "Engineering"}; !slices.Equal(j.Departments, want) {
		t.Errorf("job 1 Departments = %q, want %q", j.Departments, want)
	}
	if j.EmploymentType != "Full-time" {
		t.Errorf("job 1 EmploymentType = %q", j.EmploymentType)
	}
	if want := "2026-11-27T14:49:33Z"; j.PostedAt != want {
		t.Errorf("job 1 PostedAt = %q, want %q", j.PostedAt, want)
	}
	for id, want := range map[string]string{
		"744000160850294": "Cyprus",                          // "., , Cyprus"
		"744000159106189": "Poland",                          // ",, , Poland"
		"744000159122477": "Poland, Serbia, Cyprus, Georgia", // "..., Cyprus, , Georgia"
	} {
		for _, j := range jobs {
			if j.SourceJobID == id && !slices.Equal(j.Offices, []string{want}) {
				t.Errorf("job %s Offices = %q, want [%q]", id, j.Offices, want)
			}
		}
	}

	// totalFound 15 is reached on page one: one list request.
	if want := []string{"0"}; !slices.Equal(f.api.offsets(), want) {
		t.Errorf("offsets = %v, want %v", f.api.offsets(), want)
	}
	if n := f.careers.count(); n != 0 {
		t.Errorf("%d careers requests, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// FetchDetail: one request, the description from jobAd.sections.
// ---------------------------------------------------------------------------

func TestSmartRecruitersFetchDetail_Description(t *testing.T) {
	f := newFakeSR(t, srServeFile(t, "testdata/smartrecruiters_small_detail.json"), nil)

	d, err := f.FetchDetail(context.Background(), "acme", JobRef{SourceJobID: "1001", URL: "https://ignored.example.test/x"})
	if err != nil {
		t.Fatalf("FetchDetail: %v", err)
	}
	// The fixture writes the sections in another order; the output order is
	// fixed: company, job, qualifications, additional. "You bring" has an
	// empty text, so it is skipped with its title. Each title is a trimmed
	// heading line; the text is plain lines ("&amp;" -> "&", <li> -> "• ",
	// "&lt;" stays "<"; "&amp;amp;" is unescaped once only). One blank line
	// between sections.
	want := "About us\nWe run GPU clusters & more.\n\n" +
		"The role\nKeep things running\n• Tune <1ms paths\n• Plan capacity\n\n" +
		"Perks\n30 days off\nRemote days\nFish &amp; chips"
	if d.Description != want {
		t.Errorf("Description =\n%s\n--- want ---\n%s", d.Description, want)
	}

	reqs := f.api.all()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	if got, want := reqs[0].path, "/v1/companies/acme/postings/1001"; got != want {
		t.Errorf("request path = %q, want %q", got, want)
	}
	f.api.checkAgents(t, "api")
	if n := f.careers.count(); n != 0 {
		t.Errorf("%d careers requests, want 0", n)
	}
}

// All four sections, in the fixed order, whatever order the JSON has.
func TestSmartRecruitersFetchDetail_SectionOrderAndSkips(t *testing.T) {
	sec := func(name, title, text string) string {
		return fmt.Sprintf(`%q:{"title":%q,"text":%q}`, name, title, text)
	}
	tests := []struct {
		name     string
		sections []string
		want     string
	}{
		{
			name: "all four, reversed in the JSON",
			sections: []string{
				sec("additionalInformation", "D", "<p>d</p>"), sec("qualifications", "C", "<p>c</p>"),
				sec("jobDescription", "B", "<p>b</p>"), sec("companyDescription", "A", "<p>a</p>"),
			},
			want: "A\na\n\nB\nb\n\nC\nc\n\nD\nd",
		},
		{
			name:     "only the last",
			sections: []string{sec("additionalInformation", "D", "<p>d</p>")},
			want:     "D\nd",
		},
		{
			name:     "empty text skips title too",
			sections: []string{sec("companyDescription", "A", ""), sec("jobDescription", "B", "<p>b</p>")},
			want:     "B\nb",
		},
		{
			name:     "unknown section is ignored",
			sections: []string{sec("videos", "V", "<p>v</p>"), sec("jobDescription", "B", "<p>b</p>")},
			want:     "B\nb",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jobAd":{"sections":{` + strings.Join(tc.sections, ",") + `}}}`
			f := newFakeSR(t, srServe(body), nil)
			d, err := f.FetchDetail(context.Background(), "acme", JobRef{SourceJobID: "5"})
			if err != nil {
				t.Fatalf("FetchDetail: %v", err)
			}
			if d.Description != tc.want {
				t.Errorf("Description = %q, want %q", d.Description, tc.want)
			}
		})
	}
}

func TestSmartRecruitersFetchDetail_EmptyIDMakesNoRequest(t *testing.T) {
	f := newFakeSR(t, srServe(`{"jobAd":{"sections":{"jobDescription":{"title":"T","text":"x"}}}}`), nil)
	for _, id := range []string{"", "   "} {
		d, err := f.FetchDetail(context.Background(), "acme", JobRef{SourceJobID: id, URL: "https://jobs.example.test/Acme/1"})
		if err == nil {
			t.Errorf("id %q: expected an error, got nil", id)
		}
		if !reflect.DeepEqual(d, Detail{}) {
			t.Errorf("id %q: Detail = %+v, want the zero value", id, d)
		}
	}
	if n := f.api.count() + f.careers.count(); n != 0 {
		t.Errorf("%d requests, want 0", n)
	}
}

func TestSmartRecruitersFetchDetail_Errors(t *testing.T) {
	const okBody = `{"jobAd":{"sections":{"jobDescription":{"title":"T","text":"<p>x</p>"}}}}`
	tests := []struct {
		name         string
		handler      http.HandlerFunc
		maxBody      int64
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "404 is not found", handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"code":"RESOURCE_NOT_FOUND"}`))
		}, wantNotFound: true},
		{name: "429 is rate limited", handler: srStatus(429), wantLimited: true},
		{name: "500", handler: srStatus(500)},
		{name: "503", handler: srStatus(503)},
		{name: "bad json", handler: srServe(`{"jobAd":`)},
		{name: "html with 200", handler: srServe(`<html>Please sign in</html>`)},
		{name: "empty body", handler: srServe(``)},
		{name: "body over the limit", handler: srServe(okBody), maxBody: int64(len(okBody)) - 1},
		{name: "jobAd missing", handler: srServe(`{"id":"1"}`)},
		{name: "jobAd null", handler: srServe(`{"jobAd":null}`)},
		{name: "no sections", handler: srServe(`{"jobAd":{}}`)},
		{name: "empty sections object", handler: srServe(`{"jobAd":{"sections":{}}}`)},
		{name: "all four sections empty", handler: srServe(`{"jobAd":{"sections":{` +
			`"companyDescription":{"title":"A","text":""},"jobDescription":{"title":"B","text":""},` +
			`"qualifications":{"title":"C","text":""},"additionalInformation":{"title":"D","text":""}}}}`)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSR(t, tc.handler, nil)
			if tc.maxBody > 0 {
				f.maxBodyBytes = tc.maxBody
			}

			d, err := f.FetchDetail(context.Background(), "acme", JobRef{SourceJobID: "1"})
			if err == nil {
				t.Fatalf("expected an error, got nil (Description=%q)", d.Description)
			}
			if !reflect.DeepEqual(d, Detail{}) {
				t.Errorf("Detail = %+v, want the zero value on error", d)
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
			if n := f.api.count(); n != 1 {
				t.Errorf("%d requests, want 1 (no retry)", n)
			}
		})
	}

	// At exactly the limit the same body is accepted.
	f := newFakeSR(t, srServe(okBody), nil)
	f.maxBodyBytes = int64(len(okBody))
	if d, err := f.FetchDetail(context.Background(), "acme", JobRef{SourceJobID: "1"}); err != nil || d.Description != "T\nx" {
		t.Errorf("at the limit: Description=%q err=%v, want %q and no error", d.Description, err, "T\nx")
	}
}

func TestSmartRecruitersFetchDetail_CancelledContext(t *testing.T) {
	f := newFakeSR(t, srServe(`{"jobAd":{"sections":{"jobDescription":{"title":"T","text":"x"}}}}`), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	d, err := f.FetchDetail(ctx, "acme", JobRef{SourceJobID: "1"})
	if err == nil {
		t.Fatal("expected an error for a cancelled context, got nil")
	}
	if !reflect.DeepEqual(d, Detail{}) {
		t.Errorf("Detail = %+v, want the zero value", d)
	}
}

func TestSmartRecruitersFetchDetail_ContextTimeout(t *testing.T) {
	f := newFakeSR(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	d, err := f.FetchDetail(ctx, "acme", JobRef{SourceJobID: "1"})
	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if !reflect.DeepEqual(d, Detail{}) {
		t.Errorf("Detail = %+v, want the zero value", d)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("FetchDetail took %v; it should give up after ~50ms", elapsed)
	}
}

// The check of a new board (#75): one request, and the careers page only
// for an empty list, which an unknown board sends too.
func TestSmartRecruiters_CountJobs(t *testing.T) {
	tests := []struct {
		name         string
		jobs         int
		careers      int // status of the careers page
		want         int
		wantErr      error
		wantRequests int
	}{
		{"a board with three pages", 250, http.StatusOK, 250, nil, 1},
		{"an empty board", 0, http.StatusOK, 0, nil, 2},
		{"an unknown board", 0, http.StatusNotFound, 0, ErrNotFound, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeSR(t, srBoard(tt.jobs), srStatus(tt.careers))
			got, err := f.CountJobs(context.Background(), "acme")
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Errorf("CountJobs = %d, %v; want %d, %v", got, err, tt.want, tt.wantErr)
			}
			if requests := f.api.count() + f.careers.count(); requests != tt.wantRequests {
				t.Errorf("%d requests, want %d", requests, tt.wantRequests)
			}
		})
	}

	// Fetch refuses these pages, so the check must not count them.
	refusedPages := map[string]string{
		"an empty page of a board with 5 jobs": srPage(0, 100, 5),
		"an item without an id":                srPage(0, 100, 2, srItem("j000"), srItem("")),
	}
	for name, page := range refusedPages {
		odd := newFakeSR(t, srServe(page), nil)
		if jobCount, err := odd.CountJobs(context.Background(), "acme"); err == nil {
			t.Errorf("%s: %d jobs, want an error", name, jobCount)
		}
	}
}
