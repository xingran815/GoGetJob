package source

// Rules checked here (the contract of the Workday client):
//
//	slug "tenant/wdN/site"   exactly 3 parts, letters/digits/-/_ only, else no request
//	list request             POST .../wday/cxs/{tenant}/{site}/jobs, 20 per page
//	filter                   locationKeep words pick country ids from the first page's facets
//	never a half board       any doubt (total 2000+, repeated job, wrong count) is an error
//	item without a path      skipped and logged; a board whose first page has no path is an error
//	detail request           GET .../wday/cxs/{tenant}/{site}{externalPath}

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The client must be a Source, a DetailFetcher and a SlowSource.
var (
	_ Source        = (*Workday)(nil)
	_ DetailFetcher = (*Workday)(nil)
	_ SlowSource    = (*Workday)(nil)
)

const (
	wdSlug      = "acme/wd3/External_Careers"                           // made up
	wdHost      = "acme.wd3.myworkdayjobs.com"                          // made up
	wdBoardURL  = "https://acme.wd3.myworkdayjobs.com/External_Careers" // made up
	wdListPath  = "/wday/cxs/acme/External_Careers/jobs"
	wdDetailURL = wdBoardURL + "/job/Example-City/Platform-Engineer_JR1001"

	// wdPageSize is the number of jobs the list asks for per page.
	wdPageSize = 20
)

// wdNow is the fixed clock of every fake client. Made up, and years away
// from the real date: a client that reads the real clock fails the tests.
var wdNow = time.Date(2031, 11, 29, 15, 4, 5, 0, time.UTC)

// --- fake network ---

// wdSeen is one request exactly as the client built it.
type wdSeen struct {
	method string
	scheme string
	host   string
	path   string
	header http.Header
	body   string
}

// wdLog records the requests of one fake client.
type wdLog struct {
	mu   sync.Mutex
	seen []wdSeen
}

func (l *wdLog) add(s wdSeen) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, s)
}

func (l *wdLog) all() []wdSeen {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

func (l *wdLog) count() int { return len(l.all()) }

// wdListBody is the JSON body of a list request.
type wdListBody struct {
	Limit         int                 `json:"limit"`
	Offset        int                 `json:"offset"`
	SearchText    string              `json:"searchText"`
	AppliedFacets map[string][]string `json:"appliedFacets"`
}

// listBody decodes the body of request number index.
func (l *wdLog) listBody(t *testing.T, index int) wdListBody {
	t.Helper()
	seen := l.all()
	if index >= len(seen) {
		t.Fatalf("only %d requests, wanted number %d", len(seen), index)
	}
	var body wdListBody
	if err := json.Unmarshal([]byte(seen[index].body), &body); err != nil {
		t.Fatalf("request %d body %q is not JSON: %v", index, seen[index].body, err)
	}
	return body
}

// offsets returns the offset of each list request, in order.
func (l *wdLog) offsets(t *testing.T) []int {
	t.Helper()
	var offsets []int
	for index := range l.all() {
		offsets = append(offsets, l.listBody(t, index).Offset)
	}
	return offsets
}

// appliedFacetsText returns the raw JSON text of "appliedFacets" in request
// number index, to tell {} from null or a missing key.
func (l *wdLog) appliedFacetsText(t *testing.T, index int) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(l.all()[index].body), &fields); err != nil {
		t.Fatalf("request %d body is not a JSON object: %v", index, err)
	}
	text, found := fields["appliedFacets"]
	if !found {
		return "<missing>"
	}
	return string(text)
}

// wdTransport records each request as built (real host), then sends it on to
// the local test server.
type wdTransport struct {
	log        *wdLog
	serverHost string            // host:port of the httptest server
	forward    http.RoundTripper // sends the request on: Go's transport, or the Python worker
}

func (transport *wdTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		body, _ = io.ReadAll(request.Body)
		request.Body.Close()
	}
	transport.log.add(wdSeen{
		method: request.Method,
		scheme: request.URL.Scheme,
		host:   request.URL.Host,
		path:   request.URL.Path,
		header: request.Header.Clone(),
		body:   string(body),
	})

	forwarded := request.Clone(request.Context())
	forwarded.URL.Scheme = "http"
	forwarded.URL.Host = transport.serverHost
	forwarded.Host = transport.serverHost
	if request.Body != nil {
		forwarded.Body = io.NopCloser(bytes.NewReader(body))
		forwarded.ContentLength = int64(len(body))
	}
	return transport.forward.RoundTrip(forwarded)
}

// newWorkdayWith starts a fake server and returns a client that talks to it
// through the recording transport, with the fixed clock wdNow. Requests go
// on through wdForward: Go's transport, or the Python worker.
func newWorkdayWith(t *testing.T, handler http.HandlerFunc, maxBodyBytes int64, locationKeep []string) (*Workday, *wdLog) {
	t.Helper()
	return newWorkdayThrough(t, handler, maxBodyBytes, locationKeep, wdForward(maxBodyBytes))
}

// newWorkdayThrough is newWorkdayWith with a given forwarding transport.
func newWorkdayThrough(t *testing.T, handler http.HandlerFunc, maxBodyBytes int64, locationKeep []string, forward http.RoundTripper) (*Workday, *wdLog) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	log := new(wdLog)
	httpClient := &http.Client{Transport: &wdTransport{log: log, serverHost: server.Listener.Addr().String(), forward: forward}}
	client := NewWorkday(httpClient, maxBodyBytes, locationKeep)
	client.now = func() time.Time { return wdNow }
	return client, log
}

// newTestWorkday is newWorkdayWith with the default body limit.
func newTestWorkday(t *testing.T, handler http.HandlerFunc, locationKeep ...string) (*Workday, *wdLog) {
	t.Helper()
	return newWorkdayWith(t, handler, DefaultMaxBodyBytes, locationKeep)
}

// --- fake answers ---

// wdServe answers 200 with the given JSON text.
func wdServe(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}
}

// wdStatus answers with a bare status code.
func wdStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

// wdFail is what an answer function returns to make the server send this
// status instead of a body.
func wdFail(code int) string { return "status:" + strconv.Itoa(code) }

// wdListHandler decodes the list request and answers with what answer
// returns for its offset and appliedFacets.
func wdListHandler(answer func(offset int, applied map[string][]string) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body wdListBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		text := answer(body.Offset, body.AppliedFacets)
		if code, isFail := strings.CutPrefix(text, "status:"); isFail {
			status, _ := strconv.Atoi(code)
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(text))
	}
}

// wdIDs returns n made-up job ids: JR1001, JR1002, ...
func wdIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s%d", prefix, 1001+i)
	}
	return ids
}

// wdItem is one list item for a job id.
func wdItem(id string) string { return wdItemPosted(id, "Posted 3 Days Ago") }

func wdItemPosted(id, postedOn string) string {
	return fmt.Sprintf(`{"title":"Job %s","externalPath":"/job/Example-City/Job-%s_%s",`+
		`"locationsText":"Example City","postedOn":%q,"bulletFields":[%q]}`, id, id, id, postedOn, id)
}

// wdPage is one list answer. facets is a JSON array text, or "" for none.
func wdPage(total int, ids []string, facets string) string {
	items := make([]string, len(ids))
	for i, id := range ids {
		items[i] = wdItem(id)
	}
	page := fmt.Sprintf(`{"total":%d,"jobPostings":[%s]`, total, strings.Join(items, ","))
	if facets != "" {
		page += `,"facets":` + facets
	}
	return page + "}"
}

// wdBoard imitates the real API for a board whose jobs depend on the
// applied filter:
//   - only the first page (offset 0) carries the real total, later pages say 0
//   - an offset at or past the end answers the first page again
//   - the total never exceeds 2000
func wdBoard(jobsFor func(applied map[string][]string) []string, facets string) http.HandlerFunc {
	return wdListHandler(func(offset int, applied map[string][]string) string {
		ids := jobsFor(applied)
		if offset >= len(ids) {
			offset = 0
		}
		end := min(offset+wdPageSize, len(ids))
		if offset > 0 {
			return wdPage(0, ids[offset:end], "")
		}
		return wdPage(min(len(ids), 2000), ids[offset:end], facets)
	})
}

// wdWholeBoard is a board that ignores filters.
func wdWholeBoard(ids []string, facets string) http.HandlerFunc {
	return wdBoard(func(map[string][]string) []string { return ids }, facets)
}

// wdID is the made-up facet id of a country descriptor: "Japan" -> "id-japan".
func wdID(descriptor string) string {
	return "id-" + strings.ToLower(strings.NewReplacer(" ", "-", ",", "").Replace(descriptor))
}

// wdJobsPerCountry is the job count wdFacet gives every value. The client
// checks the filtered total against these counts, so a fake board's
// filtered answer must fit them: with one wanted country exactly
// wdJobsPerCountry jobs, with two between one and two times as many.
const wdJobsPerCountry = 5

// wdFacet is a top-level facet whose values are the descriptors, with
// ids made by wdID and wdJobsPerCountry jobs each.
func wdFacet(parameter string, descriptors ...string) string {
	return wdFacetWithCount(parameter, wdJobsPerCountry, descriptors...)
}

// wdFacetWithCount is wdFacet with another job count per value.
func wdFacetWithCount(parameter string, jobsPerValue int, descriptors ...string) string {
	values := make([]string, len(descriptors))
	for i, descriptor := range descriptors {
		values[i] = fmt.Sprintf(`{"descriptor":%q,"id":%q,"count":%d}`, descriptor, wdID(descriptor), jobsPerValue)
	}
	return fmt.Sprintf(`{"facetParameter":%q,"descriptor":%q,"values":[%s]}`, parameter, parameter, strings.Join(values, ","))
}

// wdFacets joins facets into a JSON array text.
func wdFacets(facets ...string) string { return "[" + strings.Join(facets, ",") + "]" }

// wdWorld is the countries of the made-up board used by the filter tests.
var wdWorld = []string{
	"Japan", "Brazil", "Canada", "Kenya", "Peru",
	"United States of America", "Korea, Republic of", "Russia", "The Bahamas",
}

// wdFilteredBoard is a board of 10 jobs "ALL..." whose filtered answer is
// the jobs "JR...", so a test sees which request the client read the list from.
func wdFilteredBoard(filteredCount int, facets string) http.HandlerFunc {
	return wdBoard(func(applied map[string][]string) []string {
		if len(applied) == 0 {
			return wdIDs("ALL", 10)
		}
		return wdIDs("JR", filteredCount)
	}, facets)
}

func wdJobIDs(jobs []Job) []string {
	ids := make([]string, len(jobs))
	for i, job := range jobs {
		ids[i] = job.SourceJobID
	}
	return ids
}

func wdReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return string(data)
}

// wdFixtureBoard serves a fixture as the unfiltered first page and
// filteredCount made-up jobs "JR..." for any filtered request.
func wdFixtureBoard(t *testing.T, path string, filteredCount int) http.HandlerFunc {
	t.Helper()
	fixture := wdReadFile(t, path)
	return wdListHandler(func(offset int, applied map[string][]string) string {
		if len(applied) == 0 {
			return fixture
		}
		return wdPage(filteredCount, wdIDs("JR", filteredCount), "")
	})
}

// --- basics ---

func TestWorkday_NameAndTimeout(t *testing.T) {
	client := NewWorkday(nil, 0, nil)
	if got := client.Name(); got != "workday" {
		t.Errorf("Name() = %q, want %q", got, "workday")
	}
	if got := client.FetchTimeout(); got != 10*time.Minute {
		t.Errorf("FetchTimeout() = %v, want 10m (a board needs many requests, each after the poll's pause)", got)
	}
}

func TestWorkday_BadSlugMakesNoRequest(t *testing.T) {
	badSlugs := map[string]string{
		"empty":                  "",
		"two parts":              "acme/wd3",
		"four parts":             "acme/wd3/External_Careers/extra",
		"empty tenant":           "/wd3/External_Careers",
		"empty version":          "acme//External_Careers",
		"empty site":             "acme/wd3/",
		"space":                  "acme/wd 3/External_Careers",
		"dot in tenant":          "acme.corp/wd3/External_Careers",
		"dot-dot":                "../wd3/External_Careers",
		"percent":                "acme/wd%33/External_Careers",
		"query":                  "acme/wd3/External_Careers?x=1",
		"new line":               "acme/wd3/External_Careers\n",
		"colon (host injection)": "acme/wd3:80/External_Careers",
	}
	for name, slug := range badSlugs {
		t.Run("Fetch: "+name, func(t *testing.T) {
			client, log := newTestWorkday(t, wdServe(wdPage(0, nil, "")))
			jobs, err := client.Fetch(context.Background(), slug)
			if err == nil || jobs != nil {
				t.Errorf("Fetch(%q) = %v, %v; want nil and an error", slug, jobs, err)
			}
			if n := log.count(); n != 0 {
				t.Errorf("%d requests for slug %q, want none", n, slug)
			}
		})
		t.Run("FetchDetail: "+name, func(t *testing.T) {
			client, log := newTestWorkday(t, wdServe("{}"))
			detail, err := client.FetchDetail(context.Background(), slug, JobRef{URL: wdDetailURL})
			if err == nil || !reflect.DeepEqual(detail, Detail{}) {
				t.Errorf("FetchDetail(%q) = %+v, %v; want a zero Detail and an error", slug, detail, err)
			}
			if n := log.count(); n != 0 {
				t.Errorf("%d requests for slug %q, want none", n, slug)
			}
		})
	}
}

func TestWorkday_GoodSlugCharactersAreAccepted(t *testing.T) {
	client, log := newTestWorkday(t, wdServe(wdPage(0, nil, "")))
	if _, err := client.Fetch(context.Background(), "my-acme_1/wd10/Site-Name_2"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	seen := log.all()
	if len(seen) != 1 || seen[0].host != "my-acme_1.wd10.myworkdayjobs.com" ||
		seen[0].path != "/wday/cxs/my-acme_1/Site-Name_2/jobs" {
		t.Errorf("request = %+v, want host my-acme_1.wd10.myworkdayjobs.com and the matching path", seen)
	}
}

// BoardHost is the host a request goes to, so the detail stage stops only
// that host after a 429 (issue #30).
func TestWorkday_BoardHost(t *testing.T) {
	client, log := newTestWorkday(t, wdServe(wdPage(0, nil, "")))
	if _, err := client.Fetch(context.Background(), wdSlug); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if seen := log.all(); len(seen) != 1 || seen[0].host != client.BoardHost(wdSlug) {
		t.Errorf("request went to %+v, want host BoardHost(%q) = %q", seen, wdSlug, client.BoardHost(wdSlug))
	}

	for _, c := range []struct {
		name, slug, want string
	}{
		{"two sites of one tenant share a host", "acme/wd1/AcmeInternal", "acme.wd1.myworkdayjobs.com"},
		{"host names ignore case", "Acme/wd1/AcmeCareers", "acme.wd1.myworkdayjobs.com"},
		{"another data center is another host", "acme/wd5/AcmeCareers", "acme.wd5.myworkdayjobs.com"},
		{"a bad slug names no host", "acme/wd1", ""},
	} {
		if got := client.BoardHost(c.slug); got != c.want {
			t.Errorf("%s: BoardHost(%q) = %q, want %q", c.name, c.slug, got, c.want)
		}
	}
}

func TestWorkday_ListRequestShape(t *testing.T) {
	client, log := newTestWorkday(t, wdServe(wdPage(0, nil, "")))
	if _, err := client.Fetch(context.Background(), wdSlug); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	seen := log.all()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	request := seen[0]
	if request.method != http.MethodPost || request.scheme != "https" || request.host != wdHost || request.path != wdListPath {
		t.Errorf("request = %s %s://%s%s, want POST https://%s%s",
			request.method, request.scheme, request.host, request.path, wdHost, wdListPath)
	}
	for header, want := range map[string]string{
		"User-Agent":   userAgent,
		"Content-Type": "application/json",
		"Accept":       "application/json",
	} {
		if got := request.header.Get(header); got != want {
			t.Errorf("header %s = %q, want %q", header, got, want)
		}
	}

	body := log.listBody(t, 0)
	if body.Limit != wdPageSize || body.Offset != 0 || body.SearchText != "" {
		t.Errorf("body = %+v, want limit 20, offset 0, empty searchText", body)
	}
	if text := log.appliedFacetsText(t, 0); text != "{}" {
		t.Errorf("appliedFacets = %s, want {} (an empty object, not null, not missing)", text)
	}
}

// --- field mapping ---

func TestWorkday_MapsListItemsToJobs(t *testing.T) {
	client, _ := newTestWorkday(t, wdServe(wdReadFile(t, "testdata/workday_small_list.json")))
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	want := []struct {
		id, title, location, url, postedAt string
	}{
		{ // title and location are trimmed
			"JR1001", "Platform Engineer", "Example City",
			wdBoardURL + "/job/Example-City/Platform-Engineer_JR1001", "2031-11-29T00:00:00Z",
		},
		{ // id is after the last "_" of the LAST path segment, not of the whole path
			"R-2001-1", "Data Engineer", "2 Locations",
			wdBoardURL + "/job/Some_Place/Senior-Engineer_R-2001-1", "2031-11-20T00:00:00Z",
		},
		{ // no "_" in the last segment: the whole segment; empty location; "30+" is 31 days back
			"JR1003", "Analyst", "",
			wdBoardURL + "/job/Example-City/JR1003", "2031-10-29T00:00:00Z",
		},
		{
			"JR1004", "Support Engineer", "Sample Town",
			wdBoardURL + "/job/Sample-Town/Support-Engineer_JR1004", "2031-11-28T00:00:00Z",
		},
	}
	if len(jobs) != len(want) {
		t.Fatalf("got %d jobs, want %d", len(jobs), len(want))
	}
	for i, wanted := range want {
		got := jobs[i]
		if got.SourceJobID != wanted.id || got.Title != wanted.title || got.Location != wanted.location ||
			got.URL != wanted.url || got.PostedAt != wanted.postedAt {
			t.Errorf("job %d = {id %q, title %q, location %q, url %q, postedAt %q}, want %+v",
				i, got.SourceJobID, got.Title, got.Location, got.URL, got.PostedAt, wanted)
		}
		wantOffices := []string{wanted.location}
		if wanted.location == "" {
			wantOffices = nil
		}
		if !slices.Equal(got.Offices, wantOffices) {
			t.Errorf("job %d Offices = %q, want %q", i, got.Offices, wantOffices)
		}
		if len(got.Departments) != 0 || got.EmploymentType != "" || got.Description != "" || got.Hidden {
			t.Errorf("job %d has Departments %q, EmploymentType %q, Description %q, Hidden %v; the list has none of them",
				i, got.Departments, got.EmploymentType, got.Description, got.Hidden)
		}
	}
}

func TestWorkday_PostedAtComesFromTheClockAndTheText(t *testing.T) {
	tests := []struct {
		name     string
		postedOn string
		clock    time.Time
		want     string
	}{
		// --- relative texts ---
		{"today is the clock's day", "Posted Today", wdNow, "2031-11-29T00:00:00Z"},
		{"yesterday is one day back", "Posted Yesterday", wdNow, "2031-11-28T00:00:00Z"},
		{"N days ago counts back N days", "Posted 9 Days Ago", wdNow, "2031-11-20T00:00:00Z"},
		{"1 Day Ago is yesterday too", "Posted 1 Day Ago", wdNow, "2031-11-28T00:00:00Z"},
		{"counting back crosses a month end", "Posted 30 Days Ago", wdNow, "2031-10-30T00:00:00Z"},
		{"30+ days counts as 31 days", "Posted 30+ Days Ago", wdNow, "2031-10-29T00:00:00Z"},

		// --- no date ---
		{"empty text has no date", "", wdNow, ""},
		{"unknown text has no date", "Posted Last Week", wdNow, ""},

		// --- the clock's zone ---
		{"the UTC day is used, not the clock's own zone", "Posted Today",
			time.Date(2031, 11, 30, 0, 30, 0, 0, time.FixedZone("plus2", 2*3600)), "2031-11-29T00:00:00Z"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestWorkday(t, wdServe(fmt.Sprintf(`{"total":1,"jobPostings":[%s]}`, wdItemPosted("JR1001", test.postedOn))))
			client.now = func() time.Time { return test.clock }
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("Fetch = %v, %v; want 1 job", jobs, err)
			}
			if jobs[0].PostedAt != test.want {
				t.Errorf("PostedAt = %q, want %q", jobs[0].PostedAt, test.want)
			}
		})
	}
}

// --- empty board ---

func TestWorkday_EmptyBoardIsEmptyNotNil(t *testing.T) {
	for name, keep := range map[string][]string{
		"without locationKeep": nil,
		"with locationKeep":    {"japan"},
	} {
		t.Run(name, func(t *testing.T) {
			client, log := newTestWorkday(t, wdServe(`{"total":0,"jobPostings":[],"facets":[]}`), keep...)
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil || jobs == nil || len(jobs) != 0 {
				t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", jobs, err)
			}
			if n := log.count(); n != 1 {
				t.Errorf("%d requests, want 1 (an empty board needs no more)", n)
			}
		})
	}
}

// --- reading the whole board ---

func TestWorkday_WithoutFilterReadsEveryPageOnce(t *testing.T) {
	ids := wdIDs("JR", 45)
	client, log := newTestWorkday(t, wdWholeBoard(ids, ""))
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !slices.Equal(wdJobIDs(jobs), ids) {
		t.Errorf("job ids = %v, want the 45 ids in order, each once", wdJobIDs(jobs))
	}
	// The first answer is page one; no request at offset 60, where the server
	// would answer the first page again.
	if got := log.offsets(t); !slices.Equal(got, []int{0, 20, 40}) {
		t.Errorf("offsets = %v, want [0 20 40]", got)
	}
	for index := range 3 {
		if text := log.appliedFacetsText(t, index); text != "{}" {
			t.Errorf("request %d appliedFacets = %s, want {}", index, text)
		}
	}
}

func TestWorkday_ExactlyOneFullPageIsOneRequest(t *testing.T) {
	ids := wdIDs("JR", 20)
	client, log := newTestWorkday(t, wdWholeBoard(ids, ""))
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || len(jobs) != 20 {
		t.Fatalf("Fetch = %d jobs, %v; want 20 jobs", len(jobs), err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestWorkday_BoardJustBelowTheLimitIsRead(t *testing.T) {
	ids := wdIDs("JR", 1999)
	client, log := newTestWorkday(t, wdWholeBoard(ids, ""))
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || len(jobs) != 1999 {
		t.Fatalf("Fetch = %d jobs, %v; want 1999 jobs", len(jobs), err)
	}
	if n := log.count(); n != 100 {
		t.Errorf("%d requests, want 100 (1999 jobs / 20 per page, rounded up)", n)
	}
}

// --- recorded real pages ---

func TestWorkday_ReadsRecordedPageWithCountryFacet(t *testing.T) {
	recorded := wdReadFile(t, "testdata/workday_recorded_country_facet.json")
	// Real API: page one is recorded (total 421); later pages say total 0.
	handler := wdListHandler(func(offset int, applied map[string][]string) string {
		if offset == 0 {
			return recorded
		}
		var ids []string
		for position := offset; position < min(offset+wdPageSize, 421); position++ {
			ids = append(ids, fmt.Sprintf("GEN%d", position))
		}
		return wdPage(0, ids, "")
	})
	client, log := newTestWorkday(t, handler)
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 421 {
		t.Fatalf("got %d jobs, want 421", len(jobs))
	}
	first := jobs[0]
	if first.SourceJobID != "2605549" || first.Title != "Recorded Job 1" || first.Location != "Singapore" ||
		first.URL != wdBoardURL+"/job/Singapore/Recorded-Job-1_2605549" ||
		first.PostedAt != "2031-11-26T00:00:00Z" {
		t.Errorf("first job = %+v, want the recorded Singapore job (posted 3 days before the clock)", first)
	}
	if n := log.count(); n != 22 {
		t.Errorf("%d requests, want 22 (421 jobs: offsets 0, 20, ... 420)", n)
	}
}

// facetCountryIDs returns, in facet order, the ids of the values of the
// country facet in a recorded page whose descriptor is in wanted. group is
// the facetParameter of the group facet that holds the country facet, or ""
// for a top-level one.
func facetCountryIDs(t *testing.T, path, group, parameter string, wanted []string) []string {
	t.Helper()
	type value struct {
		Descriptor     string  `json:"descriptor"`
		ID             string  `json:"id"`
		FacetParameter string  `json:"facetParameter"`
		Values         []value `json:"values"`
	}
	var page struct {
		Facets []value `json:"facets"`
	}
	if err := json.Unmarshal([]byte(wdReadFile(t, path)), &page); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	candidates := page.Facets
	if group != "" {
		for _, facet := range page.Facets {
			if facet.FacetParameter == group {
				candidates = facet.Values
			}
		}
	}
	var ids []string
	for _, facet := range candidates {
		if facet.FacetParameter != parameter {
			continue
		}
		for _, country := range facet.Values {
			if slices.Contains(wanted, country.Descriptor) {
				ids = append(ids, country.ID)
			}
		}
	}
	if len(ids) != len(wanted) {
		t.Fatalf("fixture %s has %d of the wanted countries %v, want all", path, len(ids), wanted)
	}
	return ids
}

func TestWorkday_FindsTopLevelCountryFacetInRecordedPage(t *testing.T) {
	const path = "testdata/workday_recorded_country_facet.json"
	// The recorded facet says Canada 18 and Japan 1, so 18 filtered jobs fit.
	client, log := newTestWorkday(t, wdFixtureBoard(t, path, 18), "canada", "japan")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !slices.Equal(wdJobIDs(jobs), wdIDs("JR", 18)) {
		t.Errorf("job ids = %v, want the 18 jobs of the filtered answer", wdJobIDs(jobs))
	}

	want := map[string][]string{"Country": facetCountryIDs(t, path, "", "Country", []string{"Canada", "Japan"})}
	if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
		t.Errorf("second request appliedFacets = %v, want %v", got, want)
	}
}

func TestWorkday_FindsCountryFacetOneLevelDownInRecordedPage(t *testing.T) {
	const path = "testdata/workday_recorded_nested_facet.json"
	// The recorded page says total 2000, so the filtered answer must be
	// smaller. Its facet says Brazil 1 and Canada 16, so 16 filtered jobs fit.
	// It also has the value "Remote" (560 jobs) in locationHierarchy2, so
	// the remote query is answered with 560 jobs "RM...".
	fixture := wdReadFile(t, path)
	remoteIDs := wdIDs("RM", 560)
	handler := wdListHandler(func(offset int, applied map[string][]string) string {
		switch {
		case len(applied) == 0:
			return fixture
		case applied["locationHierarchy2"] != nil && offset == 0:
			return wdPage(560, remoteIDs[:wdPageSize], "")
		case applied["locationHierarchy2"] != nil:
			return wdPage(0, remoteIDs[offset:min(offset+wdPageSize, 560)], "")
		}
		return wdPage(16, wdIDs("JR", 16), "")
	})
	client, log := newTestWorkday(t, handler, "brazil", "canada")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(jobs) != 16+560 {
		t.Errorf("got %d jobs, want the 16 of the filtered answer plus the 560 remote ones", len(jobs))
	}

	want := map[string][]string{
		"locationHierarchy1": facetCountryIDs(t, path, "locationMainGroup", "locationHierarchy1", []string{"Brazil", "Canada"}),
	}
	if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
		t.Errorf("second request appliedFacets = %v, want %v", got, want)
	}
}

func TestWorkday_RecordedPageWithTotal2000IsNeverAHalfBoard(t *testing.T) {
	const path = "testdata/workday_recorded_nested_facet.json"
	recorded := wdReadFile(t, path)
	always := wdServe(recorded)

	t.Run("no filter: error after the first request", func(t *testing.T) {
		client, log := newTestWorkday(t, always)
		jobs, err := client.Fetch(context.Background(), wdSlug)
		if err == nil || jobs != nil {
			t.Errorf("Fetch = %d jobs, %v; want nil and an error (2000 is the API's limit, the board may be bigger)", len(jobs), err)
		}
		if n := log.count(); n != 1 {
			t.Errorf("%d requests, want 1", n)
		}
	})

	t.Run("filter that still gives 2000: error after the second request", func(t *testing.T) {
		client, log := newTestWorkday(t, always, "brazil")
		jobs, err := client.Fetch(context.Background(), wdSlug)
		if err == nil || jobs != nil {
			t.Errorf("Fetch = %d jobs, %v; want nil and an error", len(jobs), err)
		}
		if n := log.count(); n != 2 {
			t.Errorf("%d requests, want 2", n)
		}
	})
}

// --- filtering by country ---

func TestWorkday_FilterAsksForTheWantedCountriesOnly(t *testing.T) {
	tests := []struct {
		name string
		keep []string
		want []string // descriptors of the countries asked for, in facet order
	}{
		// --- matching rule: whole words, case-insensitive ---
		{"one country", []string{"japan"}, []string{"Japan"}},
		{"several countries, in facet order, not keep order", []string{"kenya", "brazil"}, []string{"Brazil", "Kenya"}},
		{"the first word of a name matches", []string{"korea"}, []string{"Korea, Republic of"}},
		{"a phrase of several words matches", []string{"united states"}, []string{"United States of America"}},
		{"a leading 'The' in the descriptor does not matter", []string{"bahamas"}, []string{"The Bahamas"}},

		// --- phrases that match no country are skipped ---
		{"unknown phrase is skipped, the others are asked for", []string{"atlantis", "peru"}, []string{"Peru"}},
		{"city, region and remote words match no country", []string{"remote", "europe", "example city", "peru"}, []string{"Peru"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facets := wdFacets(wdFacet("Country", wdWorld...))
			client, log := newTestWorkday(t, wdFilteredBoard(5, facets), test.keep...)
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if !slices.Equal(wdJobIDs(jobs), wdIDs("JR", 5)) {
				t.Errorf("job ids = %v, want the 5 jobs of the filtered answer", wdJobIDs(jobs))
			}

			var wantIDs []string
			for _, descriptor := range test.want {
				wantIDs = append(wantIDs, wdID(descriptor))
			}
			want := map[string][]string{"Country": wantIDs}
			if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
				t.Errorf("second request appliedFacets = %v, want %v", got, want)
			}
			if text := log.appliedFacetsText(t, 0); text != "{}" {
				t.Errorf("first request appliedFacets = %s, want {}", text)
			}
		})
	}
}

func TestWorkday_FilteredListIsReadFromTheSecondRequest(t *testing.T) {
	ids := wdIDs("JR", 45)
	handler := wdBoard(func(applied map[string][]string) []string {
		if len(applied) == 0 {
			return wdIDs("ALL", 100)
		}
		return ids
	}, wdFacets(wdFacetWithCount("Country", 25, wdWorld...))) // Japan 25 + Kenya 25: 45 jobs fit
	client, log := newTestWorkday(t, handler, "japan", "kenya")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !slices.Equal(wdJobIDs(jobs), ids) {
		t.Errorf("job ids = %v, want the 45 filtered ids, none of the unfiltered board", wdJobIDs(jobs))
	}

	// The unfiltered first page is only for the facets; the filtered list is
	// read again from offset 0.
	if got := log.offsets(t); !slices.Equal(got, []int{0, 0, 20, 40}) {
		t.Errorf("offsets = %v, want [0 0 20 40]", got)
	}
	want := map[string][]string{"Country": {wdID("Japan"), wdID("Kenya")}}
	for index := 1; index < 4; index++ {
		if got := log.listBody(t, index).AppliedFacets; !reflect.DeepEqual(got, want) {
			t.Errorf("request %d appliedFacets = %v, want %v", index, got, want)
		}
	}
}

func TestWorkday_CountryNamedPhraseMustMatchWholeWords(t *testing.T) {
	// "us" is inside "Russia" but is not a word of it.
	facets := wdFacets(wdFacet("Country", "Russia", "Japan", "Brazil"))
	client, log := newTestWorkday(t, wdFilteredBoard(5, facets), "us")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || jobs == nil || len(jobs) != 0 {
		t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", jobs, err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1: never send an empty id list, the server would ignore the filter", n)
	}
}

func TestWorkday_NoWantedCountryGivesEmptyBoardWithoutSecondRequest(t *testing.T) {
	facets := wdFacets(wdFacet("Country", wdWorld...))
	client, log := newTestWorkday(t, wdFilteredBoard(5, facets), "remote", "europe", "example city")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || jobs == nil || len(jobs) != 0 {
		t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", jobs, err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestWorkday_WantedCountryWithoutIDIsAnError(t *testing.T) {
	facets := `[{"facetParameter":"Country","descriptor":"Country","values":[` +
		`{"descriptor":"Japan","id":"","count":5},{"descriptor":"Brazil","id":"id-brazil","count":5}]}]`
	client, log := newTestWorkday(t, wdFilteredBoard(5, facets), "japan")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err == nil || jobs != nil {
		t.Errorf("Fetch = %v, %v; want nil and an error", jobs, err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1: no filtered request without an id", n)
	}
}

// --- recognising the country facet ---

func TestWorkday_CountryFacetIsRecognisedByItsValues(t *testing.T) {
	// A facet of 10 places that has one country name among them.
	places := wdFacet("Location", "Example City", "Sample Town", "Japan", "Made-up Harbor", "Test Village",
		"Demo Springs", "Fake Falls", "Mock Hill", "Pretend Bay", "Dummy Ridge")
	categories := wdFacet("jobFamilyGroup", "Engineering", "Sales", "Support")
	fixtureNested := wdReadFile(t, "testdata/workday_small_first_page_nested_facet.json")
	fixtureTop := wdReadFile(t, "testdata/workday_small_first_page_top_facet.json")

	// A group facet whose country facet has an unusual name, and a
	// decoy city facet beside it.
	nestedCustom := `[{"facetParameter":"locationGroup","values":[` +
		`{"facetParameter":"siteType","descriptor":"Site Type","values":[{"descriptor":"Office","id":"id-office","count":1}]},` +
		strings.Replace(wdFacet("Location_Country_Custom", "Japan", "Peru", "Kenya"), `"descriptor":"Location_Country_Custom"`, `"descriptor":"Where"`, 1) +
		`]}]`

	tests := []struct {
		name      string
		firstPage string // the unfiltered answer
		keep      []string
		wantParam string
		wantIDs   []string
		wantJobs  int // jobs of the filtered answer: the count the facet gives the wanted country
	}{
		{"top-level facet", fixtureTop, []string{"canada"}, "Country", []string{"id-canada"}, 1},
		{"nested one level down, beside type and site facets", fixtureNested, []string{"peru"}, "locationHierarchy1", []string{"id-peru"}, 2},
		{"unusual facetParameter name, found by its values",
			wdPage(3, wdIDs("ALL", 3), wdFacets(categories, places, wdFacet("Location_Country_Custom", wdWorld...))),
			[]string{"peru"}, "Location_Country_Custom", []string{wdID("Peru")}, wdJobsPerCountry},
		{"unusual name inside a group facet",
			wdPage(3, wdIDs("ALL", 3), nestedCustom),
			[]string{"kenya"}, "Location_Country_Custom", []string{wdID("Kenya")}, wdJobsPerCountry},
		{"a country-named place among 10 places is not the facet",
			wdPage(3, wdIDs("ALL", 3), wdFacets(places, wdFacet("Country", wdWorld...))),
			[]string{"japan"}, "Country", []string{wdID("Japan")}, wdJobsPerCountry},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := wdListHandler(func(offset int, applied map[string][]string) string {
				if len(applied) == 0 {
					return test.firstPage
				}
				if applied["locationHierarchy2"] != nil {
					// The nested fixture's "Remote" value (1 job): a job query 1
					// found already, so the job count stays the same.
					return wdPage(1, wdIDs("JR", 1), "")
				}
				return wdPage(test.wantJobs, wdIDs("JR", test.wantJobs), "")
			})
			client, log := newTestWorkday(t, handler, test.keep...)
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil || len(jobs) != test.wantJobs {
				t.Fatalf("Fetch = %d jobs, %v; want the %d filtered jobs", len(jobs), err, test.wantJobs)
			}
			want := map[string][]string{test.wantParam: test.wantIDs}
			if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
				t.Errorf("second request appliedFacets = %v, want %v", got, want)
			}
		})
	}
}

// A board without a country facet and without a site facet cannot be
// filtered. Below the cap it is read whole, unfiltered; the pre-filter
// then judges its jobs.
func TestWorkday_NoUsablePlaceFacetReadsASmallBoardWhole(t *testing.T) {
	ids := wdIDs("JR", 25)
	tests := map[string]string{
		"facets missing":              "",
		"facets empty":                "[]",
		"only a job category facet":   wdFacets(wdFacet("jobFamilyGroup", "Engineering", "Sales")),
		"places under another name":   wdFacets(wdFacet("Office", "Example City", "Sample Town", "Japan")),
		"only a group of non-country": `[{"facetParameter":"locationGroup","values":[` + wdFacet("sites", "Example City", "Sample Town") + `]}]`,
	}
	for name, facets := range tests {
		t.Run(name, func(t *testing.T) {
			client, log := newTestWorkday(t, wdWholeBoard(ids, facets), "japan")
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil || !slices.Equal(wdJobIDs(jobs), ids) {
				t.Fatalf("Fetch = %v, %v; want all 25 jobs of the board", wdJobIDs(jobs), err)
			}
			if got := log.offsets(t); !slices.Equal(got, []int{0, 20}) {
				t.Errorf("offsets = %v, want [0 20]: the board read page by page", got)
			}
			for index := range log.count() {
				if got := log.appliedFacetsText(t, index); got != "{}" {
					t.Errorf("request %d appliedFacets = %s, want {}: no filter", index, got)
				}
			}
		})
	}
}

// At the cap the whole board cannot be read: the jobs after the cut would
// be delisted.
func TestWorkday_NoUsablePlaceFacetAtTheCapIsAnError(t *testing.T) {
	page := wdPage(2000, wdIDs("JR", 20), wdFacets(wdFacet("jobFamilyGroup", "Engineering", "Sales")))
	client, log := newTestWorkday(t, wdServe(page), "japan")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err == nil || jobs != nil {
		t.Errorf("Fetch = %d jobs, %v; want nil and an error", len(jobs), err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// --- never a half board ---

func TestWorkday_AnyDoubtAboutTheBoardIsAnError(t *testing.T) {
	firstPageOf25 := wdPage(25, wdIDs("JR", 20), "")

	// pagesOf25 answers page one with total 25 and every later request with later.
	pagesOf25 := func(later string) http.HandlerFunc {
		return wdListHandler(func(offset int, applied map[string][]string) string {
			if offset == 0 {
				return firstPageOf25
			}
			return later
		})
	}
	const noPath = `{"title":"T","locationsText":"X","postedOn":"","bulletFields":[]}`

	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		// --- the API's limit ---
		{"first page says total 2000", wdServe(wdPage(2000, wdIDs("JR", 20), ""))},
		{"first page says total above 2000", wdServe(wdPage(2500, wdIDs("JR", 20), ""))},

		// --- a total that does not fit the page ---
		{"first page says total 0 but has jobs", wdServe(wdPage(0, wdIDs("JR", 20), ""))},
		{"first page says total 5 but has no jobs", wdServe(`{"total":5,"jobPostings":[]}`)},
		{"first page says a total below 0", wdServe(`{"total":-1,"jobPostings":[]}`)},

		// --- an answer without total or jobPostings ---
		{"first page is {}", wdServe(`{}`)},
		{"first page is an error message", wdServe(`{"message":"x"}`)},
		{"first page has total but no jobPostings", wdServe(`{"total":5}`)},
		{"first page has jobPostings but no total", wdServe(`{"jobPostings":[` + wdItem("JR1001") + `]}`)},
		{"later page is {}", pagesOf25(`{}`)},
		{"later page is an error message", pagesOf25(`{"message":"x"}`)},
		{"later page has no jobPostings", pagesOf25(`{"total":5}`)},
		{"later page has no total", pagesOf25(`{"jobPostings":[` + wdItem("JR1021") + `]}`)},

		// --- fewer jobs than the total ---
		{"empty page before total jobs were read", pagesOf25(wdPage(0, nil, ""))},
		{"total 25 but page two has only 3: the next request repeats page one",
			wdListHandler(func(offset int, applied map[string][]string) string {
				switch offset {
				case 0:
					return firstPageOf25
				case 20:
					return wdPage(0, wdIDs("JR", 23)[20:], "")
				}
				return firstPageOf25
			})},
		{"total 5 but only 4 items: the next request repeats page one",
			wdListHandler(func(offset int, applied map[string][]string) string {
				return wdPage(5, wdIDs("JR", 4), "")
			})},

		// --- more jobs than the total ---
		{"total 5 but 6 items", wdServe(wdPage(5, wdIDs("JR", 6), ""))},

		// --- the same job twice ---
		{"the server answers the first page again", wdListHandler(func(offset int, applied map[string][]string) string {
			return wdPage(25, wdIDs("JR", 20), "")
		})},
		{"a job twice on one page", wdServe(wdPage(3, []string{"JR1001", "JR1002", "JR1001"}, ""))},
		{"board changed while reading: a job of page one shows again on page two",
			pagesOf25(wdPage(0, []string{"JR1005", "JR1021", "JR1022", "JR1023", "JR1024"}, ""))},

		// --- items without an id ---
		{"externalPath empty", wdServe(`{"total":1,"jobPostings":[{"title":"T","externalPath":"","locationsText":"X","postedOn":"","bulletFields":[]}]}`)},
		{"externalPath missing", wdServe(`{"total":1,"jobPostings":[` + noPath + `]}`)},
		{"externalPath does not start with a slash", wdServe(`{"total":1,"jobPostings":[{"title":"T","externalPath":"job/Example-City/X_JR1","locationsText":"X","postedOn":"","bulletFields":[]}]}`)},

		// --- a failing page ---
		{"page two answers 500", pagesOf25(wdFail(500))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestWorkday(t, test.handler)
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err == nil || jobs != nil {
				t.Errorf("Fetch = %d jobs, %v; want nil and an error", len(jobs), err)
			}
		})
	}
}

// --- one odd item without a path (issue #22, part C) ---

// wdItemWithoutPath is a list item as seen on two real boards: no title,
// no path, only bulletFields. The id is made up.
const wdItemWithoutPath = `{"bulletFields":["JR9001"]}`

// wdCaptureLog sends the standard logger's output to a buffer for this test.
func wdCaptureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// wdSkipLines returns the logged lines about skipped items.
func wdSkipLines(logged *bytes.Buffer) []string {
	var skipLines []string
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "skip item without path") {
			skipLines = append(skipLines, strings.TrimSpace(line))
		}
	}
	return skipLines
}

// The skipped item is one of the total: total 25 = 20 jobs on page one +
// 4 jobs and the odd item on page two. No third request is sent.
func TestWorkday_SkippedItemCountsTowardTheTotal(t *testing.T) {
	logged := wdCaptureLog(t)
	ids := wdIDs("JR", 24)
	pageTwo := `{"total":0,"jobPostings":[` + strings.Join([]string{
		wdItem(ids[20]), wdItem(ids[21]), wdItemWithoutPath, wdItem(ids[22]), wdItem(ids[23]),
	}, ",") + `]}`
	handler := wdListHandler(func(offset int, applied map[string][]string) string {
		if offset == 0 {
			return wdPage(25, ids[:20], "")
		}
		return pageTwo
	})
	client, requests := newTestWorkday(t, handler)

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := wdJobIDs(jobs); !slices.Equal(got, ids) {
		t.Errorf("job ids = %q, want the 24 jobs %q", got, ids)
	}
	if got, want := requests.offsets(t), []int{0, 20}; !slices.Equal(got, want) {
		t.Errorf("request offsets = %v, want %v", got, want)
	}
	want := `workday: skip item without path board=acme/wd3/External_Careers offset=22 bulletFields=["JR9001"]`
	if skipLines := wdSkipLines(logged); len(skipLines) != 1 || !strings.HasSuffix(skipLines[0], want) {
		t.Errorf("skip lines = %q, want one ending with %q (offset: its place in the whole list)", skipLines, want)
	}
}

// The no-path rule is checked once per board, not per query: a country
// query whose only item is odd gives no job, and the remote jobs are kept.
func TestWorkday_QueryWithOnlyAnOddItemKeepsTheOtherJobs(t *testing.T) {
	logged := wdCaptureLog(t)
	facets := wdFacets(wdFacetWithCount("Country", 1, wdWorld...), wdLocationType) // 9 countries, 1 job each
	handler := wdListHandler(func(offset int, applied map[string][]string) string {
		switch {
		case len(applied) == 0:
			return wdPage(9, wdIDs("ALL", 9), facets)
		case applied["locationType"] != nil:
			return wdPage(wdJobsPerCountry, wdIDs("RM", wdJobsPerCountry), "")
		}
		return `{"total":1,"jobPostings":[` + wdItemWithoutPath + `]}` // the wanted country
	})
	client, requests := newTestWorkday(t, handler, "japan", "remote")

	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v; one odd item in one query must not fail the whole board", err)
	}
	if got, want := wdJobIDs(jobs), wdIDs("RM", wdJobsPerCountry); !slices.Equal(got, want) {
		t.Errorf("job ids = %q, want the remote jobs %q", got, want)
	}
	if n := requests.count(); n != 3 {
		t.Errorf("%d requests, want 3: unfiltered, wanted country, remote", n)
	}
	if skipLines := wdSkipLines(logged); len(skipLines) != 1 {
		t.Errorf("skip lines = %q, want 1", skipLines)
	}
}

func TestWorkday_FilteredReadAlsoNeverReturnsAHalfBoard(t *testing.T) {
	// Each row's Japan count equals its filtered total, so the answer passes
	// the count check and fails for the reason in its name.
	tests := []struct {
		name        string
		jobsInJapan int
		filtered    func(offset int) string
	}{
		{"filtered first page says total 2000", 2000, func(offset int) string { return wdPage(2000, wdIDs("JR", 20), "") }},
		{"filtered first page has no total", 45, func(offset int) string { return `{"jobPostings":[]}` }},
		{"filtered first page says 0 jobs, but the facet said 45", 45, func(offset int) string { return wdPage(0, nil, "") }},
		{"filtered first page has fewer jobs than the facet said", 45, func(offset int) string { return wdPage(3, wdIDs("JR", 3), "") }},
		{"more jobs than the facet said (the server ignored the filter)", 12, func(offset int) string { return wdPage(15, wdIDs("ALL", 15), "") }},
		{"filtered page two answers 500", 45, func(offset int) string {
			if offset == 0 {
				return wdPage(45, wdIDs("JR", 20), "")
			}
			return wdFail(500)
		}},
		{"filtered list repeats the first page", 45, func(offset int) string { return wdPage(45, wdIDs("JR", 20), "") }},
		{"filtered list is short", 45, func(offset int) string {
			if offset == 0 {
				return wdPage(45, wdIDs("JR", 20), "")
			}
			return wdPage(0, nil, "")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			facets := wdFacets(wdFacetWithCount("Country", test.jobsInJapan, wdWorld...))
			handler := wdListHandler(func(offset int, applied map[string][]string) string {
				if len(applied) == 0 {
					return wdPage(100, wdIDs("ALL", 20), facets)
				}
				return test.filtered(offset)
			})
			client, _ := newTestWorkday(t, handler, "japan")
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err == nil || jobs != nil {
				t.Errorf("Fetch = %d jobs, %v; want nil and an error", len(jobs), err)
			}
		})
	}
}

// --- statuses and other failures ---

// wdStatusCases is shared by the list and the detail request.
var wdStatusCases = []struct {
	name    string
	code    int
	wantErr error // nil: a plain error, neither sentinel
}{
	{"404 is not found", http.StatusNotFound, ErrNotFound},
	{"422 is not found", http.StatusUnprocessableEntity, ErrNotFound},
	{"429 is rate limited", http.StatusTooManyRequests, ErrRateLimited},
	{"500 is a plain error", http.StatusInternalServerError, nil},
}

func checkSentinel(t *testing.T, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatal("err = nil, want an error")
	}
	if want != nil && !errors.Is(err, want) {
		t.Errorf("err = %v, want errors.Is %v", err, want)
	}
	if want == nil && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrRateLimited)) {
		t.Errorf("err = %v, want a plain error (neither ErrNotFound nor ErrRateLimited)", err)
	}
	if prefix := "workday " + wdSlug + ":"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("err = %q, want it to start with %q", err, prefix)
	}
}

func TestWorkday_ListStatuses(t *testing.T) {
	for _, test := range wdStatusCases {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestWorkday(t, wdStatus(test.code))
			jobs, err := client.Fetch(context.Background(), wdSlug)
			checkSentinel(t, err, test.wantErr)
			if errors.Is(err, ErrAfterFirstPage) {
				t.Errorf("err = %v, but the first page failed", err)
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil", jobs)
			}
		})
	}
}

// The first page answered, so the board exists: the error of a later request
// says so, also beside ErrNotFound.
func TestWorkday_LaterFailureIsMarked(t *testing.T) {
	tests := []struct {
		name         string
		locationKeep []string // empty: the whole board, page by page
	}{
		{"page two of the whole board", nil},
		{"query for the wanted countries", []string{"japan"}},
	}
	for _, test := range tests {
		for _, status := range wdStatusCases {
			t.Run(test.name+", "+status.name, func(t *testing.T) {
				isFirstRequest := true
				client, _ := newTestWorkday(t, wdListHandler(func(int, map[string][]string) string {
					if !isFirstRequest {
						return wdFail(status.code)
					}
					isFirstRequest = false
					return wdPage(45, wdIDs("JR", 20), wdFacets(wdFacetWithCount("Country", 45, wdWorld...)))
				}), test.locationKeep...)

				_, err := client.Fetch(context.Background(), wdSlug)
				checkSentinel(t, err, status.wantErr)
				if !errors.Is(err, ErrAfterFirstPage) {
					t.Errorf("err = %v, want ErrAfterFirstPage in it", err)
				}
			})
		}
	}
}

func TestWorkday_ListOtherFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		handler http.HandlerFunc
		maxBody int64
		ctx     context.Context
	}{
		{"invalid JSON", wdServe(`{"total":`), DefaultMaxBodyBytes, context.Background()},
		{"body larger than the limit", wdServe(wdPage(20, wdIDs("JR", 20), "")), 100, context.Background()},
		{"already cancelled context", wdServe(wdPage(0, nil, "")), DefaultMaxBodyBytes, cancelled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newWorkdayWith(t, test.handler, test.maxBody, nil)
			jobs, err := client.Fetch(test.ctx, wdSlug)
			if err == nil || jobs != nil {
				t.Errorf("Fetch = %v, %v; want nil and an error", jobs, err)
			}
		})
	}
}

// --- FetchDetail ---

func TestWorkday_DetailRequestShape(t *testing.T) {
	client, log := newTestWorkday(t, wdServe(wdReadFile(t, "testdata/workday_small_detail.json")))
	if _, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL}); err != nil {
		t.Fatalf("FetchDetail: %v", err)
	}
	seen := log.all()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	request := seen[0]
	wantPath := "/wday/cxs/acme/External_Careers/job/Example-City/Platform-Engineer_JR1001"
	if request.method != http.MethodGet || request.scheme != "https" || request.host != wdHost || request.path != wantPath {
		t.Errorf("request = %s %s://%s%s, want GET https://%s%s",
			request.method, request.scheme, request.host, request.path, wdHost, wantPath)
	}
	if request.body != "" {
		t.Errorf("body = %q, want none", request.body)
	}
	if got := request.header.Get("User-Agent"); got != userAgent {
		t.Errorf("User-Agent = %q, want %q", got, userAgent)
	}
	if got := request.header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
}

func TestWorkday_DetailTurnsHTMLIntoLines(t *testing.T) {
	client, _ := newTestWorkday(t, wdServe(wdReadFile(t, "testdata/workday_small_detail.json")))
	detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
	if err != nil {
		t.Fatalf("FetchDetail: %v", err)
	}
	if want := "About the job\n• Go & C++"; detail.Description != want {
		t.Errorf("Description = %q, want %q", detail.Description, want)
	}
}

// The list has no employment type and says "Posted 30+ Days Ago" for an
// older job; the detail has both (fixture: "2026-11-26", "Full time").
func TestWorkday_DetailBringsPostedAtAndEmploymentType(t *testing.T) {
	client, _ := newTestWorkday(t, wdServe(wdReadFile(t, "testdata/workday_small_detail.json")))
	detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
	if err != nil {
		t.Fatalf("FetchDetail: %v", err)
	}
	if want := "2026-11-26T00:00:00Z"; detail.PostedAt != want {
		t.Errorf("PostedAt = %q, want %q (the list's format)", detail.PostedAt, want)
	}
	if want := "Full time"; detail.EmploymentType != want {
		t.Errorf("EmploymentType = %q, want %q", detail.EmploymentType, want)
	}
}

func TestPostedAtFromDate(t *testing.T) {
	tests := map[string]string{
		"2026-11-26":               "2026-11-26T00:00:00Z",
		" 2026-11-26 ":             "2026-11-26T00:00:00Z", // spaces around it are cut
		"":                         "",                     // no date: unknown
		"26.11.2026":               "",                     // not a plain date
		"2026-11-26T08:00:00.000Z": "",                     // a timestamp, not a date: unknown rather than guessed
	}
	for startDate, want := range tests {
		if got := postedAtFromDate(startDate); got != want {
			t.Errorf("postedAtFromDate(%q) = %q, want %q", startDate, got, want)
		}
	}
}

// The list says only "2 Locations" for a job with several places; the
// detail has them. All place names here are made up.
func TestWorkday_DetailListsEveryPlace(t *testing.T) {
	tests := map[string]struct {
		locationJSON string // the location fields of the detail answer
		wantLocation string
		wantOffices  []string
	}{
		"main place first, then the additional ones": {
			`"location": "Example City", "additionalLocations": ["Other City", "Third City"]`,
			"Example City; Other City; Third City", []string{"Example City", "Other City", "Third City"},
		},
		"spaces around a place are cut": {
			`"location": " Example City ", "additionalLocations": ["  Other City"]`,
			"Example City; Other City", []string{"Example City", "Other City"},
		},
		"an empty main place is left out": {
			`"location": "", "additionalLocations": ["Other City"]`,
			"Other City", []string{"Other City"},
		},
		"an empty or blank additional place is left out": {
			`"location": "Example City", "additionalLocations": ["", "   ", "Other City"]`,
			"Example City; Other City", []string{"Example City", "Other City"},
		},
		"no location fields: both stay empty": {
			`"title": "Platform Engineer"`,
			"", nil,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			body := `{"jobPostingInfo": {"jobDescription": "<p>About the job</p>", ` + tc.locationJSON + `}}`
			client, _ := newTestWorkday(t, wdServe(body))
			detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
			if err != nil {
				t.Fatalf("FetchDetail: %v", err)
			}
			if detail.Location != tc.wantLocation {
				t.Errorf("Location = %q, want %q", detail.Location, tc.wantLocation)
			}
			if !slices.Equal(detail.Offices, tc.wantOffices) {
				t.Errorf("Offices = %q, want %q", detail.Offices, tc.wantOffices)
			}
		})
	}
}

func TestWorkday_DetailURLMustBeAJobPageOfThisBoard(t *testing.T) {
	tests := map[string]string{
		"empty URL":                             "",
		"another host":                          "https://other.wd3.myworkdayjobs.com/External_Careers/job/Example-City/X_JR1",
		"another tenant, same site":             "https://acme2.wd3.myworkdayjobs.com/External_Careers/job/Example-City/X_JR1",
		"another version":                       "https://acme.wd5.myworkdayjobs.com/External_Careers/job/Example-City/X_JR1",
		"another site":                          "https://acme.wd3.myworkdayjobs.com/Other_Site/job/Example-City/X_JR1",
		"a site that only starts like this one": "https://acme.wd3.myworkdayjobs.com/External_Careers2/job/Example-City/X_JR1",
		"not even a Workday host":               "https://example.test/External_Careers/job/Example-City/X_JR1",
		"the bare board URL":                    wdBoardURL,
		"the board URL with a slash only":       wdBoardURL + "/",
	}
	for name, url := range tests {
		t.Run(name, func(t *testing.T) {
			client, log := newTestWorkday(t, wdServe(wdReadFile(t, "testdata/workday_small_detail.json")))
			detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1", URL: url})
			if err == nil || !reflect.DeepEqual(detail, Detail{}) {
				t.Errorf("FetchDetail(%q) = %+v, %v; want a zero Detail and an error", url, detail, err)
			}
			if n := log.count(); n != 0 {
				t.Errorf("%d requests for %q, want none", n, url)
			}
		})
	}
}

func TestWorkday_DetailWithoutDescriptionIsAnError(t *testing.T) {
	tests := map[string]string{
		"empty string":       `{"jobPostingInfo":{"jobDescription":""}}`,
		"HTML with no text":  `{"jobPostingInfo":{"jobDescription":"<div> <br/> </div><p></p>"}}`,
		"no description key": `{"jobPostingInfo":{"title":"T"}}`,
		"no jobPostingInfo":  `{}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			client, _ := newTestWorkday(t, wdServe(body))
			detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
			if err == nil || !reflect.DeepEqual(detail, Detail{}) {
				t.Errorf("FetchDetail = %+v, %v; want a zero Detail and an error", detail, err)
			}
		})
	}
}

func TestWorkday_DetailStatuses(t *testing.T) {
	for _, test := range wdStatusCases {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestWorkday(t, wdStatus(test.code))
			detail, err := client.FetchDetail(context.Background(), wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
			checkSentinel(t, err, test.wantErr)
			if !reflect.DeepEqual(detail, Detail{}) {
				t.Errorf("detail = %+v, want zero", detail)
			}
		})
	}
}

func TestWorkday_DetailOtherFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	good := wdReadFile(t, "testdata/workday_small_detail.json")

	tests := []struct {
		name    string
		handler http.HandlerFunc
		maxBody int64
		ctx     context.Context
	}{
		{"invalid JSON", wdServe(`{"jobPostingInfo":`), DefaultMaxBodyBytes, context.Background()},
		{"body larger than the limit", wdServe(good), 100, context.Background()},
		{"already cancelled context", wdServe(good), DefaultMaxBodyBytes, cancelled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newWorkdayWith(t, test.handler, test.maxBody, nil)
			detail, err := client.FetchDetail(test.ctx, wdSlug, JobRef{SourceJobID: "JR1001", URL: wdDetailURL})
			if err == nil || !reflect.DeepEqual(detail, Detail{}) {
				t.Errorf("FetchDetail = %+v, %v; want a zero Detail and an error", detail, err)
			}
		})
	}
}

// --- found by the review: cases the first tests did not cover ---

// A status other than 200 fails even when its body looks like a job list.
func TestWorkday_OnlyStatus200IsRead(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusForbidden, http.StatusAccepted} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			client, _ := newTestWorkday(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				w.Write([]byte(wdPage(3, wdIDs("JR", 3), "")))
			})
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err == nil || jobs != nil {
				t.Errorf("Fetch = %d jobs, %v; want nil and an error", len(jobs), err)
			}
		})
	}
}

// A facet that only looks like the country facet must not decide that the
// company has no wanted job: that answer delists every job of the company.
// It is not used; without another usable facet the board is read whole.
func TestWorkday_CountryFacetMustCoverTheWholeBoard(t *testing.T) {
	// The real country facet is not recognised (names in another language,
	// made up), and two offices in city states look like countries.
	unknownCountries := wdFacetWithCount("Country", 10, "Nihon", "Brasilien", "Kanada", "Japan")
	cityStateOffices := wdFacetWithCount("Office", 2, "Singapore", "Hong Kong")
	facets := wdFacets(unknownCountries, cityStateOffices)

	ids := wdIDs("ALL", 40)
	client, log := newTestWorkday(t, wdWholeBoard(ids, facets), "japan")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || !slices.Equal(wdJobIDs(jobs), ids) {
		t.Errorf("Fetch = %v, %v; want all 40 jobs: facet Office covers 4 of 40 jobs", wdJobIDs(jobs), err)
	}
	if got := log.appliedFacetsText(t, 0) + log.appliedFacetsText(t, 1); got != "{}{}" {
		t.Errorf("appliedFacets = %s, want {}{}: no filter", got)
	}
}

// A country facet that misses one job is not swapped for the site facet:
// site names may lack the wanted country ("Munich (MDC)"), and every job
// there would be delisted until the country facet covers again. The board
// is read whole.
func TestWorkday_CountryFacetNotCoveringReadsWholeBoardNotSites(t *testing.T) {
	countries := wdFacetWithCount("Country", 33, "Japan", "Brazil", "Peru") // 99 of 100 jobs
	sites := wdFacetWithCount("locations", 25, wdSites...)                  // 100 of 100 jobs
	ids := wdIDs("ALL", 100)
	client, log := newTestWorkday(t, wdWholeBoard(ids, wdFacets(countries, sites)), "peru")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || !slices.Equal(wdJobIDs(jobs), ids) {
		t.Fatalf("Fetch = %d jobs, %v; want all 100 jobs of the board", len(jobs), err)
	}
	for index := range log.count() {
		if got := log.appliedFacetsText(t, index); got != "{}" {
			t.Errorf("request %d appliedFacets = %s, want {}: no site filter", index, got)
		}
	}
}

func TestWorkday_HalfCountryNamesMakeACountryFacet(t *testing.T) {
	fiveCountries := []string{"Japan", "Brazil", "Canada", "Kenya", "Peru"}
	fivePlaces := []string{"Example City", "Sample Town", "Test Village", "Demo Springs", "Fake Falls"}

	t.Run("5 of 10 values are countries: found", func(t *testing.T) {
		facets := wdFacets(wdFacet("Mixed", append(slices.Clone(fiveCountries), fivePlaces...)...))
		client, _ := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "peru")
		jobs, err := client.Fetch(context.Background(), wdSlug)
		if err != nil || len(jobs) != wdJobsPerCountry {
			t.Errorf("Fetch = %d jobs, %v; want the %d filtered jobs", len(jobs), err, wdJobsPerCountry)
		}
	})

	t.Run("4 of 10 values are countries: not a country facet", func(t *testing.T) {
		facets := wdFacets(wdFacet("Mixed", append(slices.Clone(fiveCountries[:4]), append(slices.Clone(fivePlaces), "Mock Hill")...)...))
		client, _ := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "peru")
		jobs, err := client.Fetch(context.Background(), wdSlug)
		if err != nil || !slices.Equal(wdJobIDs(jobs), wdIDs("ALL", 10)) {
			t.Errorf("Fetch = %v, %v; want the 10 jobs of the unfiltered board", wdJobIDs(jobs), err)
		}
	})
}

// A keep entry without a letter must not match every country.
func TestWorkday_KeepWordWithoutLettersMatchesNoCountry(t *testing.T) {
	facets := wdFacets(wdFacet("Country", wdWorld...))
	client, log := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "", "--", " ")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || jobs == nil || len(jobs) != 0 {
		t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", jobs, err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// The next offset is the number of jobs received, not a multiple of 20.
func TestWorkday_ShortPagesSkipNoJob(t *testing.T) {
	ids := wdIDs("JR", 40)
	const jobsPerPage = 15 // made up: a server that sends less than asked for
	handler := wdListHandler(func(offset int, applied map[string][]string) string {
		end := min(offset+jobsPerPage, len(ids))
		if offset == 0 {
			return wdPage(len(ids), ids[:end], "")
		}
		return wdPage(0, ids[offset:end], "")
	})
	client, log := newTestWorkday(t, handler)
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || !slices.Equal(wdJobIDs(jobs), ids) {
		t.Errorf("Fetch = %v, %v; want all 40 ids in order", wdJobIDs(jobs), err)
	}
	if got := log.offsets(t); !slices.Equal(got, []int{0, 15, 30}) {
		t.Errorf("offsets = %v, want [0 15 30]", got)
	}
}

func TestWorkday_JobIDIsAfterTheLastUnderscore(t *testing.T) {
	page := `{"total":1,"jobPostings":[{"title":"T","externalPath":"/job/Example-City/Senior_Staff_Engineer_JR1001",` +
		`"locationsText":"Example City","postedOn":"","bulletFields":[]}]}`
	client, _ := newTestWorkday(t, wdServe(page))
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || len(jobs) != 1 || jobs[0].SourceJobID != "JR1001" {
		t.Errorf("Fetch = %v, %v; want one job with id JR1001", wdJobIDs(jobs), err)
	}
}

// main passes 0 when the config file sets no limit.
func TestWorkday_BodyLimitZeroMeansTheDefault(t *testing.T) {
	client, _ := newWorkdayWith(t, wdServe(wdPage(3, wdIDs("JR", 3), "")), 0, nil)
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || len(jobs) != 3 {
		t.Errorf("Fetch = %d jobs, %v; want 3 jobs", len(jobs), err)
	}
}

func TestWorkday_PostedOnIgnoresCaseAndOuterSpaces(t *testing.T) {
	for _, postedOn := range []string{"  Posted Today ", "POSTED TODAY", "posted 0 days ago"} {
		client, _ := newTestWorkday(t, wdServe(fmt.Sprintf(`{"total":1,"jobPostings":[%s]}`, wdItemPosted("JR1001", postedOn))))
		jobs, err := client.Fetch(context.Background(), wdSlug)
		if err != nil || len(jobs) != 1 || jobs[0].PostedAt != "2031-11-29T00:00:00Z" {
			t.Errorf("postedOn %q: Fetch = %v, %v; want PostedAt 2031-11-29T00:00:00Z", postedOn, jobs, err)
		}
	}
}

// The check of a new board (#75): one request, whatever the board's size.
func TestWorkday_CountJobsSendsOneRequest(t *testing.T) {
	client, log := newTestWorkday(t, wdWholeBoard(wdIDs("JR", 300), ""), "japan")
	jobCount, err := client.CountJobs(context.Background(), "acme/wd1/AcmeCareers")
	if err != nil || jobCount != 300 {
		t.Errorf("CountJobs = %d, %v; want 300", jobCount, err)
	}
	if log.count() != 1 {
		t.Errorf("%d requests, want 1", log.count())
	}

	limited, log := newTestWorkday(t, wdStatus(http.StatusTooManyRequests))
	if _, err := limited.CountJobs(context.Background(), "acme/wd1/AcmeCareers"); !errors.Is(err, ErrRateLimited) || log.count() != 1 {
		t.Errorf("a 429: err = %v after %d requests, want ErrRateLimited after 1", err, log.count())
	}

	// Fetch refuses this page, so the check must not count it.
	odd, _ := newTestWorkday(t, wdServe(`{"total":5,"jobPostings":[{"title":"a"}]}`))
	if jobCount, err := odd.CountJobs(context.Background(), "acme/wd1/AcmeCareers"); err == nil {
		t.Errorf("a page without job paths: %d jobs, want an error", jobCount)
	}
}
