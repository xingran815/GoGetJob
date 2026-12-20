package main

import (
	"bytes"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// Rules for `gogetjob discover add <url>` (#103):
//   - the board found on the website becomes a candidate: status new, source
//     "manual", website as typed, name from the page;
//   - a board that is a company or a candidate already only gets a line;
//   - no board: the lines say so, the exit code is 1 and the website is saved
//     as unsupported (#104; rules: discover_unsupported_test.go).
//
// How a board is found: internal/board/resolve_test.go. All sites are made up
// and answer inside the test.

// brokenPage is a page whose request fails with an error that holds text of
// the site, as the one for a wrong certificate does.
const brokenPage = "broken"

// websiteTransport answers every request with the page of its URL, or a 404.
type websiteTransport map[string]string

func (pages websiteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if pages[request.URL.String()] == brokenPage {
		return nil, errors.New("certificate is valid for a\x1b[31mb.test")
	}
	answer := httptest.NewRecorder()
	if page, isThere := pages[request.URL.String()]; isThere {
		answer.WriteString(page)
	} else {
		answer.WriteHeader(http.StatusNotFound)
	}
	return answer.Result(), nil
}

// runAdd adds the board of website, which consists of pages, and returns what
// the command printed.
func runAdd(db *sql.DB, website string, pages websiteTransport) (printed string, err error) {
	resolver := board.Resolver{
		Sources:     initSources(nil, 0, nil, source.JSONLDConfig{}),
		Pages:       source.NewPageReader(&http.Client{Transport: pages}, 0),
		MaxRequests: board.DefaultResolveMaxRequests,
	}
	var out bytes.Buffer
	err = addBoardOfWebsite(db, resolver, website, &out)
	return out.String(), err
}

func TestDiscoverAdd_ABoardBecomesACandidateOnce(t *testing.T) {
	db := newTestDB(t)
	const website = "https://www.example.com/"
	pages := websiteTransport{website: `<title>ExampleCo</title><a href="https://jobs.ashbyhq.com/exampleco">Jobs</a>`}
	start := time.Now().Truncate(time.Second) // the database stores whole seconds

	printed, err := runAdd(db, website, pages)
	if err != nil || printed != "candidate added: ashby exampleco (ExampleCo)\n" {
		t.Errorf("first call: %q, %v", printed, err)
	}
	candidate, err := store.LoadCandidate(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	foundAt, err := time.Parse(time.RFC3339, candidate.FoundAt)
	if err != nil || foundAt.Before(start) || foundAt.After(time.Now()) {
		t.Errorf("found_at = %q, want the time of the call", candidate.FoundAt)
	}
	candidate.FoundAt = ""
	want := store.Candidate{ID: 1, ATS: "ashby", Slug: "exampleco", Name: "ExampleCo", Website: website, Source: "manual", Status: store.CandidateNew, Examples: []store.VetExample{}}
	if !reflect.DeepEqual(candidate, want) {
		t.Errorf("candidate = %+v, want %+v", candidate, want)
	}

	printed, err = runAdd(db, website, pages)
	if err != nil || printed != "already a candidate: ashby exampleco (ExampleCo)\n" {
		t.Errorf("second call: %q, %v", printed, err)
	}
	if candidates := listNewCandidates(t, db); len(candidates) != 1 {
		t.Errorf("candidates = %q, want one", candidates)
	}
}

func TestDiscoverAdd_ACompanyIsNoNewCandidate(t *testing.T) {
	db := newTestDB(t)
	if _, err := store.AddCompany(t.Context(), db, "Example Co", "lever", "example-co"); err != nil {
		t.Fatal(err)
	}
	// The address is a board, so it has no name.
	printed, err := runAdd(db, "https://jobs.lever.co/example-co", nil)
	if err != nil || printed != "already a company: lever example-co\n" {
		t.Errorf("printed %q, %v", printed, err)
	}
	if candidates := listNewCandidates(t, db); len(candidates) != 0 {
		t.Errorf("candidates = %q, want none", candidates)
	}
}

func TestDiscoverAdd_NoBoardIsAnErrorAndNoNewCandidate(t *testing.T) {
	const website = "https://www.example.com/"
	tests := []struct {
		name        string
		page        string
		wantPrinted string // before the line about the saved candidate
	}{
		{"nothing at all", "<p>Hello</p>", "no board found for https://www.example.com/\n"},
		{"a job system without a client", `<a href="https://jobs.example-ats.test/example-co">Jobs</a>`,
			"no board found for https://www.example.com/\njob system: jobs.example-ats.test\n"},
		{"a careers page that cannot be read", `<a href="/careers">Careers</a>`,
			"no board found for https://www.example.com/\nnot read: https://www.example.com/careers: unexpected status 404\n"},
		{"hidden characters of the site are not printed", `<a href="https://jobs.example` + "\u009b" + `2J.test/">Jobs</a>`,
			"no board found for https://www.example.com/\njob system: jobs.example 2J.test\n"},
		{"nor those in the reason of a careers page that cannot be read", `<a href="/broken-jobs">Jobs</a>`,
			"no board found for https://www.example.com/\nnot read: https://www.example.com/broken-jobs: fetch: certificate is valid for a [31mb.test\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			printed, err := runAdd(db, website, websiteTransport{website: tt.page, website + "broken-jobs": brokenPage})
			beforeSaved, _, _ := strings.Cut(printed, "unsupported candidate added: ")
			if !errors.Is(err, errNoBoardFound) || beforeSaved != tt.wantPrinted || strings.ContainsAny(printed, "\x1b\u009b") {
				t.Errorf("printed %q, %v; want %q", printed, err, tt.wantPrinted)
			}
			if candidates := listNewCandidates(t, db); len(candidates) != 0 {
				t.Errorf("candidates = %q, want none", candidates)
			}
		})
	}
}

func TestDiscoverAdd_APageThatCannotBeReadIsOneErrorLine(t *testing.T) {
	pages := websiteTransport{"https://www.example.com/broken": brokenPage}
	for website, wantReason := range map[string]string{
		"https://www.example.com/gone":   "unexpected status 404",
		"https://www.example.com/broken": "fetch: certificate is valid for a [31mb.test",
	} {
		printed, err := runAdd(newTestDB(t), website, pages)
		if want := "discover add: " + website + ": " + wantReason; printed != "" || err == nil || err.Error() != want {
			t.Errorf("printed %q, err = %q; want only the error %q", printed, err, want)
		}
	}
}

// A copied address can hold a character that turns the text around it.
func TestDiscoverAdd_RefusesAHiddenCharacterInTheAddress(t *testing.T) {
	db := newTestDB(t)
	printed, err := runAdd(db, "https://jobs.lever.co/example-co?\u202e", nil)
	if want := "discover add: the address has a hidden character, type it by hand"; printed != "" || err == nil || err.Error() != want {
		t.Errorf("printed %q, err = %v; want only the error %q", printed, err, want)
	}
	if candidates := listNewCandidates(t, db); len(candidates) != 0 {
		t.Errorf("candidates = %q, want none", candidates)
	}
}

func TestLoadResolver(t *testing.T) {
	tests := []struct {
		name, discoverKeys string
		wantMaxRequests    int
		wantErr            string
	}{
		{"no key: the default", "", 5, ""},
		{"key set", "  resolve_max_requests: 3\n", 3, ""},
		{"0 could read no website", "  resolve_max_requests: 0\n", 0, "discover.resolve_max_requests: must be greater than 0"},
		{"negative", "  resolve_max_requests: -1\n", 0, "discover.resolve_max_requests: must be greater than 0"},
		{"a mistake in the pause", "  request_delay: 5\n", 0, "discover.request_delay: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath, _ := writeVetFiles(t, tt.discoverKeys)
			resolver, err := loadResolver(configPath)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), configPath) {
					t.Errorf("err = %v, want %q and the file name in it", err, tt.wantErr)
				}
				return
			}
			if err != nil || resolver.MaxRequests != tt.wantMaxRequests || resolver.Pacer == nil || resolver.Pages == nil {
				t.Errorf("resolver = %+v, %v; want %d requests, a pacer and a page reader", resolver, err, tt.wantMaxRequests)
			}
		})
	}
}

func TestLoadResolver_UsesThePauseOfADiscoveryRunAndTheBodyLimitOfThePoll(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	const config = "poll:\n  max_body_mb: 3\ndiscover:\n  request_delay: 8s\n  request_jitter: 4s\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	resolver, err := loadResolver(configPath)

	if err != nil {
		t.Fatal(err)
	}
	if want := source.NewSlowRequestPacer(8*time.Second, 4*time.Second, nil); !reflect.DeepEqual(resolver.Pacer, want) {
		t.Errorf("pacer = %+v, want %+v", resolver.Pacer, want)
	}
	if maxBodyBytes := reflect.ValueOf(resolver.Pages).Elem().FieldByName("maxBodyBytes").Int(); maxBodyBytes != 3<<20 {
		t.Errorf("body limit = %d bytes, want 3 MB", maxBodyBytes)
	}
}

// The wiring in main.go: the exit codes, and the guard of the real program. No
// request goes out: the proxy that would get it is on a private address too.
func TestBinary_DiscoverAdd(t *testing.T) {
	workDir := t.TempDir()
	proxy := startCountingProxy(t)
	gogetjob := buildGogetjob(t, workDir, proxy.url)
	dbPath := workDir + "/test.db"
	gogetjob.runWantExitZero(t, "-db", dbPath, "migrate")

	for _, run := range []struct {
		args       []string
		wantOutput string
		wantExit   int
	}{
		{[]string{"https://example-co.jobs.personio.de/"}, "candidate added: personio example-co\n", 0},
		{[]string{"https://www.example.test/"}, "discover add: https://www.example.test/: ", 1},
		{[]string{"http://www.example.test/"}, `scheme "http", want https`, 1},
		{nil, "usage:", 1},
		{[]string{"https://www.example.test/", "Example"}, "usage:", 1},
	} {
		output, err := gogetjob.run(t, append([]string{"-db", dbPath, "-config", workDir + "/none.yaml", "discover", "add"}, run.args...)...)
		if exitCode := exitCodeOf(err); exitCode != run.wantExit || !strings.Contains(string(output), run.wantOutput) {
			t.Errorf("discover add %q: exit %d, want %d and %q; output:\n%s", run.args, exitCode, run.wantExit, run.wantOutput, output)
		}
	}
	if requests := proxy.requests.Load(); requests != 0 {
		t.Errorf("%d requests, want none", requests)
	}
}
