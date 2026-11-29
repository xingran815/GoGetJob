package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakePersonio is a Personio client whose two hosts are local servers, plus
// what each server saw. The .de host answers deHandler, the .com host
// comHandler; a nil handler answers 404 like Personio does for an unknown
// board.
type fakePersonio struct {
	*Personio
	deURL, comURL     string
	deCalls, comCalls *atomic.Int32
	dePath, comPath   *atomic.Value // last request path, string
	deUA              *atomic.Value // last User-Agent, string
}

func newFakePersonio(t *testing.T, deHandler, comHandler http.HandlerFunc) *fakePersonio {
	t.Helper()
	f := &fakePersonio{
		deCalls: new(atomic.Int32), comCalls: new(atomic.Int32),
		dePath: new(atomic.Value), comPath: new(atomic.Value), deUA: new(atomic.Value),
	}
	wrap := func(h http.HandlerFunc, calls *atomic.Int32, path *atomic.Value, ua *atomic.Value) http.HandlerFunc {
		if h == nil {
			h = personioNotFound
		}
		return func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			path.Store(r.URL.Path)
			if ua != nil {
				ua.Store(r.UserAgent())
			}
			h(w, r)
		}
	}
	de := httptest.NewServer(wrap(deHandler, f.deCalls, f.dePath, f.deUA))
	t.Cleanup(de.Close)
	com := httptest.NewServer(wrap(comHandler, f.comCalls, f.comPath, nil))
	t.Cleanup(com.Close)

	f.Personio = NewPersonio(de.Client(), DefaultMaxBodyBytes)
	f.deHost = de.URL + "/%s"
	f.comHost = com.URL + "/%s"
	f.deURL, f.comURL = de.URL, com.URL
	return f
}

// personioNotFound answers like Personio for an unknown board: 404 and an
// HTML page.
func personioNotFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte(`<html><body>Not found</body></html>`))
}

// serveXML answers 200 with the given XML text.
func serveXML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.Write([]byte(body))
	}
}

// serveXMLFile answers 200 with a fixture file.
func serveXMLFile(t *testing.T, path string) http.HandlerFunc {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return serveXML(string(body))
}

// onePositionFeed is a feed with one job whose createdAt is the given text.
func onePositionFeed(createdAt string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<workzag-jobs><position><id>7</id><office>Bonn</office><name>T</name>
<jobDescriptions></jobDescriptions><createdAt>` + createdAt + `</createdAt></position></workzag-jobs>`
}

func TestPersonioName(t *testing.T) {
	// Must match companies.ats in the database and the key in initSources.
	if got := NewPersonio(nil, 0).Name(); got != "personio" {
		t.Errorf("Name() = %q, want %q", got, "personio")
	}
}

func TestNewPersonio_DefaultHosts(t *testing.T) {
	p := NewPersonio(nil, 0)
	if want := "https://%s.jobs.personio.de"; p.deHost != want {
		t.Errorf("deHost = %q, want %q", p.deHost, want)
	}
	if want := "https://%s.jobs.personio.com"; p.comHost != want {
		t.Errorf("comHost = %q, want %q", p.comHost, want)
	}
}

// ---------------------------------------------------------------------------
// Happy path: hand-written fixture, so every expected value is known.
// ---------------------------------------------------------------------------

func TestPersonioFetch_ParsesJobs(t *testing.T) {
	f := newFakePersonio(t, serveXMLFile(t, "testdata/personio_small.xml"), nil)

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("got %d jobs, want 3", len(jobs))
	}

	// Job 1: untrimmed title, additionalOffices with a repeat and a blank,
	// department == recruitingCategory, three description sections.
	j := jobs[0]
	if j.SourceJobID != "1001" {
		t.Errorf("SourceJobID = %q", j.SourceJobID)
	}
	if j.Title != "GPU Cluster Engineer (m/w/d)" {
		t.Errorf("Title = %q, want it trimmed", j.Title)
	}
	// The feed has no URL field: root + "/job/" + id, on the host that answered.
	if want := f.deURL + "/acme/job/1001"; j.URL != want {
		t.Errorf("URL = %q, want %q", j.URL, want)
	}
	// office, then additionalOffices: "Munich" is a repeat, "   " is blank,
	// " Leipzig " is trimmed.
	if want := []string{"Munich", "Berlin", "Leipzig"}; !slices.Equal(j.Offices, want) {
		t.Errorf("Offices = %q, want %q", j.Offices, want)
	}
	// Joined with "; " and no remote suffix.
	if want := "Munich; Berlin; Leipzig"; j.Location != want {
		t.Errorf("Location = %q, want %q", j.Location, want)
	}
	// recruitingCategory equals department, so it is listed once.
	if want := []string{"Infrastructure"}; !slices.Equal(j.Departments, want) {
		t.Errorf("Departments = %q, want %q", j.Departments, want)
	}
	if j.EmploymentType != "permanent" {
		t.Errorf("EmploymentType = %q, want it as sent", j.EmploymentType)
	}
	if want := "2026-11-19T16:20:45Z"; j.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q", j.PostedAt, want)
	}
	if j.Hidden {
		t.Error("Hidden = true; the feed lists published jobs only")
	}
	// Each section: trimmed name as a heading line, then its HTML as plain
	// lines ("&amp;" in the CDATA becomes "&", each <li> a "• " line),
	// sections separated by one blank line, in feed order.
	wantDesc := "About us\nWe build GPU clusters & more.\n\n" +
		"What you'll do\n• Run NCCL tests\n• Tune InfiniBand & RoCE\n\n" +
		"What we offer\nRemote days\n30 days off"
	if j.Description != wantDesc {
		t.Errorf("Description =\n%s\n--- want ---\n%s", j.Description, wantDesc)
	}

	// Job 2: optional elements missing (no recruitingCategory, no
	// additionalOffices, no salaryInformation, no keywords).
	r := jobs[1]
	if r.SourceJobID != "1002" || r.Title != "Site Reliability Engineer" {
		t.Errorf("job 2 = %q / %q", r.SourceJobID, r.Title)
	}
	if want := f.deURL + "/acme/job/1002"; r.URL != want {
		t.Errorf("URL = %q, want %q", r.URL, want)
	}
	if want := []string{"Remote NRW"}; !slices.Equal(r.Offices, want) {
		t.Errorf("Offices = %q, want %q", r.Offices, want)
	}
	// One office: no "; ", and no "Remote" suffix even though the name says so.
	if want := "Remote NRW"; r.Location != want {
		t.Errorf("Location = %q, want %q", r.Location, want)
	}
	if want := []string{"Operations"}; !slices.Equal(r.Departments, want) {
		t.Errorf("Departments = %q, want %q", r.Departments, want)
	}
	if r.EmploymentType != "temporary" {
		t.Errorf("EmploymentType = %q", r.EmploymentType)
	}
	// 10:00 at +02:00 is 08:00 UTC.
	if want := "2026-11-20T08:00:00Z"; r.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q", r.PostedAt, want)
	}
	// <div> and <br> are line breaks.
	if want := "Your role\nKeep things running\non call"; r.Description != want {
		t.Errorf("Description = %q, want %q", r.Description, want)
	}

	// Job 3: no employmentType, unparsable createdAt, a section without a
	// name and a section without a value.
	e := jobs[2]
	if e.EmploymentType != "" {
		t.Errorf("EmploymentType = %q, want empty", e.EmploymentType)
	}
	if e.PostedAt != "" {
		t.Errorf("PostedAt = %q, want empty for an unparsable createdAt", e.PostedAt)
	}
	// Empty name: only the body. Empty value: only the heading.
	if want := "Only body\n\nOnly heading"; e.Description != want {
		t.Errorf("Description = %q, want %q", e.Description, want)
	}
}

func TestPersonioFetch_PostedAt(t *testing.T) {
	tests := []struct {
		name      string
		createdAt string
		want      string
	}{
		{name: "utc offset", createdAt: "2026-11-19T16:20:45+00:00", want: "2026-11-19T16:20:45Z"},
		{name: "positive offset is converted", createdAt: "2026-11-19T16:20:45+02:00", want: "2026-11-19T14:20:45Z"},
		{name: "negative offset is converted", createdAt: "2026-11-19T22:30:00-05:00", want: "2026-11-20T03:30:00Z"},
		{name: "unparsable", createdAt: "yesterday", want: ""},
		{name: "empty", createdAt: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakePersonio(t, serveXML(onePositionFeed(tt.createdAt)), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			if jobs[0].PostedAt != tt.want {
				t.Errorf("PostedAt = %q, want %q", jobs[0].PostedAt, tt.want)
			}
		})
	}
}

func TestPersonioFetch_RequestURL(t *testing.T) {
	f := newFakePersonio(t, serveXML(`<workzag-jobs></workzag-jobs>`), nil)
	if _, err := f.Fetch(context.Background(), "acme"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got, want := f.dePath.Load(), "/acme/xml"; got != want {
		t.Errorf("request path = %v, want %q", got, want)
	}
	if got := f.deUA.Load(); got != userAgent {
		t.Errorf("User-Agent = %v, want %q", got, userAgent)
	}
	if n := f.comCalls.Load(); n != 0 {
		t.Errorf(".com host called %d times, want 0 when .de has the board", n)
	}
}

// A slug with a hyphen and digits is legal.
func TestPersonioFetch_HyphenAndDigitsInSlug(t *testing.T) {
	f := newFakePersonio(t, serveXML(`<workzag-jobs></workzag-jobs>`), nil)
	if _, err := f.Fetch(context.Background(), "My-Co-2"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got, want := f.dePath.Load(), "/My-Co-2/xml"; got != want {
		t.Errorf("request path = %v, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Slug check: the slug becomes part of a host name, so anything but ASCII
// letters, digits and "-" is refused before any request is made.
// ---------------------------------------------------------------------------

func TestPersonioFetch_BadSlug(t *testing.T) {
	for _, slug := range []string{"", "a/b", "evil.example.com", "a b", "acme?x=1", "a@b", "acme:80", "ünï", "acme\n", "a_b"} {
		t.Run(fmt.Sprintf("%q", slug), func(t *testing.T) {
			f := newFakePersonio(t, serveXML(`<workzag-jobs></workzag-jobs>`), serveXML(`<workzag-jobs></workzag-jobs>`))
			jobs, err := f.Fetch(context.Background(), slug)
			if err == nil {
				t.Fatalf("expected an error for slug %q, got nil", slug)
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", jobs)
			}
			if n := f.deCalls.Load() + f.comCalls.Load(); n != 0 {
				t.Errorf("%d requests were made, want 0", n)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// .com host: a board missing on .de is looked up on .com.
// ---------------------------------------------------------------------------

func TestPersonioFetch_ComHostFallback(t *testing.T) {
	f := newFakePersonio(t, nil, serveXMLFile(t, "testdata/personio_small.xml"))

	jobs, err := f.Fetch(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("got %d jobs, want 3", len(jobs))
	}
	if f.deCalls.Load() != 1 || f.comCalls.Load() != 1 {
		t.Errorf("calls: .de %d, .com %d; want 1 and 1", f.deCalls.Load(), f.comCalls.Load())
	}
	if got, want := f.comPath.Load(), "/acme/xml"; got != want {
		t.Errorf(".com request path = %v, want %q", got, want)
	}
	// The job URL uses the host that answered 200.
	for _, j := range jobs {
		if want := f.comURL + "/acme/job/" + j.SourceJobID; j.URL != want {
			t.Errorf("URL = %q, want %q", j.URL, want)
		}
	}
}

// Only a 404 means "maybe on .com". 500 or 429 on .de is returned as is,
// without asking .com.
func TestPersonioFetch_NoComCallOnOtherErrors(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		f := newFakePersonio(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }, nil)
		jobs, err := f.Fetch(context.Background(), "acme")
		if err == nil {
			t.Errorf("status %d: expected an error", status)
		}
		if jobs != nil {
			t.Errorf("status %d: jobs = %v, want nil", status, jobs)
		}
		if n := f.comCalls.Load(); n != 0 {
			t.Errorf("status %d: .com host called %d times, want 0", status, n)
		}
	}
}

// ---------------------------------------------------------------------------
// Errors: same contract as the other sources, (nil, err) on any failure,
// and 404 / 429 carry the sentinel errors the poller checks with errors.Is.
// ---------------------------------------------------------------------------

func TestPersonioFetch_Errors(t *testing.T) {
	status := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			w.Write([]byte(body))
		}
	}
	tests := []struct {
		name         string
		de, com      http.HandlerFunc
		wantNotFound bool
		wantLimited  bool
	}{
		{name: "404 on both hosts is not found", de: nil, com: nil, wantNotFound: true},
		{name: "429 is rate limited", de: status(429, ""), wantLimited: true},
		{name: "404 then 429 is rate limited", de: nil, com: status(429, ""), wantLimited: true},
		{name: "500 is neither", de: status(500, "")},
		{name: "404 then 500 is neither", de: nil, com: status(500, "")},
		{name: "html page with 200", de: serveXML(`<!DOCTYPE html><html><head><title>Login</title></head><body><p>Please sign in</p></body></html>`)},
		{name: "xml with another root", de: serveXML(`<?xml version="1.0"?><feed><entry><id>1</id></entry></feed>`)},
		{name: "plain text with 200", de: serveXML(`hello`)},
		{name: "empty body with 200", de: serveXML(``)},
		{name: "broken xml", de: serveXML(`<workzag-jobs><position><id>1</id><name>T`)},
		{name: "mismatched tags", de: serveXML(`<workzag-jobs><position></workzag-jobs>`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePersonio(t, tc.de, tc.com)

			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%v)", jobs)
			}
			if jobs != nil {
				t.Errorf("expected nil jobs on error, got %d", len(jobs))
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err: %v)", got, tc.wantNotFound, err)
			}
			if got := errors.Is(err, ErrRateLimited); got != tc.wantLimited {
				t.Errorf("errors.Is(err, ErrRateLimited) = %v, want %v (err: %v)", got, tc.wantLimited, err)
			}
		})
	}
}

// An empty board is a success: nil error, 0 jobs, so the poller may delist.
func TestPersonioFetch_EmptyBoard(t *testing.T) {
	for _, body := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>` + "\n\n" + `<workzag-jobs>` + "\n\n" + `</workzag-jobs>`,
		`<workzag-jobs/>`,
	} {
		f := newFakePersonio(t, serveXML(body), nil)
		jobs, err := f.Fetch(context.Background(), "acme")
		if err != nil {
			t.Fatalf("empty board should not be an error, got: %v", err)
		}
		if jobs == nil || len(jobs) != 0 {
			t.Errorf("jobs = %#v, want an empty, non-nil slice", jobs)
		}
	}
}

// A body over the limit is an error of its own. The body here is complete,
// well-formed XML that is one byte too long, so only the size check can
// refuse it.
func TestPersonioFetch_BodyTooLarge(t *testing.T) {
	body := `<workzag-jobs><position><id>1</id><name>Engineer</name></position></workzag-jobs>`
	f := newFakePersonio(t, serveXML(body), nil)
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

// A 200 answer that is a <workzag-jobs> root but not a usable board must
// fail: returned as a success it would delist the company's real jobs.
func TestPersonioFetch_NotAUsableBoard(t *testing.T) {
	bodies := map[string]string{
		"error element instead of positions": `<workzag-jobs><error>maintenance</error></workzag-jobs>`,
		"positions under another name":       `<workzag-jobs><job><id>1</id></job></workzag-jobs>`,
		"position without an id":             `<workzag-jobs><position><id>1</id><name>A</name></position><position><name>B</name></position></workzag-jobs>`,
		"position with a blank id":           `<workzag-jobs><position><id>  </id><name>A</name></position></workzag-jobs>`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			f := newFakePersonio(t, serveXML(body), nil)
			jobs, err := f.Fetch(context.Background(), "acme")
			if err == nil {
				t.Fatalf("expected an error, got nil (jobs=%d)", len(jobs))
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", jobs)
			}
		})
	}
}

func TestPersonioFetch_CancelledContext(t *testing.T) {
	f := newFakePersonio(t, serveXML(`<workzag-jobs></workzag-jobs>`), nil)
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

func TestPersonioFetch_ContextTimeout(t *testing.T) {
	f := newFakePersonio(t, func(w http.ResponseWriter, r *http.Request) {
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

// ---------------------------------------------------------------------------
// Real data: Polarise's board, downloaded 2026-11-29 (11 jobs). Only check
// things that must hold for every job, since values change when it is
// re-downloaded.
// ---------------------------------------------------------------------------

func TestPersonioFetch_RealFixture(t *testing.T) {
	f := newFakePersonio(t, serveXMLFile(t, "testdata/personio_polarise.xml"), nil)

	jobs, err := f.Fetch(context.Background(), "polarise")
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 11 {
		t.Fatalf("got %d jobs, want 11", len(jobs))
	}
	seen := map[string]bool{}
	for i, j := range jobs {
		if j.SourceJobID == "" || j.Title == "" || j.URL == "" || j.Description == "" {
			t.Errorf("job %d has an empty required field: %+v", i, j)
		}
		if want := f.deURL + "/polarise/job/" + j.SourceJobID; j.URL != want {
			t.Errorf("job %d URL = %q, want %q", i, j.URL, want)
		}
		if strings.Contains(j.Description, "<li") || strings.Contains(j.Description, "<ul") || strings.Contains(j.Description, "<p>") {
			t.Errorf("job %d description still has HTML tags", i)
		}
		if j.Title != strings.TrimSpace(j.Title) {
			t.Errorf("job %d title %q is not trimmed", i, j.Title)
		}
		if j.Hidden {
			t.Errorf("job %d is Hidden", i)
		}
		if seen[j.SourceJobID] {
			t.Errorf("job ID %s appears twice", j.SourceJobID)
		}
		seen[j.SourceJobID] = true
	}
}
