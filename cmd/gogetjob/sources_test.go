package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/poller"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// Every ATS that `company add` accepts needs a client in initSources, under
// the same name: a company whose ATS has no client fails every poll.
func TestInitSources_OneClientPerATS(t *testing.T) {
	sources := initSources(nil, 0, nil, source.JSONLDConfig{})

	var names []string
	for name, client := range sources {
		names = append(names, name)
		if client.Name() != name {
			t.Errorf("sources[%q].Name() = %q, want the same name", name, client.Name())
		}
	}
	sort.Strings(names)

	want := []string{"ashby", "greenhouse", "jsonld", "lever", "personio", "smartrecruiters", "workday"}
	if !slices.Equal(names, want) {
		t.Errorf("initSources has %v, want %v", names, want)
	}
}

// toServer sends every request to the fake server at serverHost, whatever
// host the client asked for, and keeps the request bodies.
type toServer struct {
	serverHost string   // host:port of the httptest server
	bodies     []string // request bodies, in order
}

func (transport *toServer) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		body, _ = io.ReadAll(request.Body)
		request.Body.Close()
	}
	transport.bodies = append(transport.bodies, string(body))

	forwarded := request.Clone(request.Context())
	forwarded.URL.Scheme = "http"
	forwarded.URL.Host = transport.serverHost
	forwarded.Host = transport.serverHost
	forwarded.Body = io.NopCloser(bytes.NewReader(body))
	forwarded.ContentLength = int64(len(body))
	return http.DefaultTransport.RoundTrip(forwarded)
}

// The location.keep words of the pre-filter file reach the Workday client:
// its second request asks the board for the wanted country only, and Fetch
// returns that country's jobs.
//
// Fake board (made up): 3 jobs, 2 in Japan and 1 in Brazil. The pre-filter
// file keeps "japan".
func TestInitPollSources_PrefilterKeepWordsReachTheWorkdayClient(t *testing.T) {
	const countryFacet = `"facets": [{"facetParameter": "Country", "descriptor": "Country", "values": [
		{"descriptor": "Japan", "id": "id-japan", "count": 2},
		{"descriptor": "Brazil", "id": "id-brazil", "count": 1}]}]`
	const jobA = `{"title": "Job A", "externalPath": "/job/Example-City/Job-A_JR1001", "locationsText": "Example City", "postedOn": "Posted Today"}`
	const jobB = `{"title": "Job B", "externalPath": "/job/Example-City/Job-B_JR1002", "locationsText": "Example City", "postedOn": "Posted Today"}`
	const jobC = `{"title": "Job C", "externalPath": "/job/Sample-Town/Job-C_JR1003", "locationsText": "Sample Town", "postedOn": "Posted Today"}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), "id-japan") {
			fmt.Fprintf(w, `{"total": 2, "jobPostings": [%s, %s], %s}`, jobA, jobB, countryFacet)
			return
		}
		fmt.Fprintf(w, `{"total": 3, "jobPostings": [%s, %s, %s], %s}`, jobA, jobB, jobC, countryFacet)
	}))
	t.Cleanup(server.Close)
	transport := &toServer{serverHost: server.Listener.Addr().String()}

	prefilterPath := filepath.Join(t.TempDir(), "prefilter.yaml")
	if err := os.WriteFile(prefilterPath, []byte("location:\n  keep: [japan]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sources, err := initPollSources(&http.Client{Transport: transport}, 0, prefilterPath, source.JSONLDConfig{}, "")
	if err != nil {
		t.Fatalf("initPollSources: %v", err)
	}
	jobs, err := sources["workday"].Fetch(context.Background(), "acme/wd1/AcmeCareers")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.SourceJobID)
	}
	if want := []string{"JR1001", "JR1002"}; !slices.Equal(ids, want) {
		t.Errorf("job ids = %q, want %q (the jobs in the kept country only)", ids, want)
	}
	if len(transport.bodies) != 2 {
		t.Fatalf("%d requests, want 2 (whole board, then the kept country)", len(transport.bodies))
	}
	if filtered := transport.bodies[1]; !strings.Contains(filtered, "id-japan") || strings.Contains(filtered, "id-brazil") {
		t.Errorf("second request body = %s, want a filter with id-japan and without id-brazil", filtered)
	}
}

// A missing pre-filter file is not an error: the Workday client then reads
// whole boards, and every ATS still has its client.
func TestInitPollSources_MissingPrefilterFileStillGivesAllClients(t *testing.T) {
	sources, err := initPollSources(nil, 0, filepath.Join(t.TempDir(), "none.yaml"), source.JSONLDConfig{}, "")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if want := len(initSources(nil, 0, nil, source.JSONLDConfig{})); len(sources) != want {
		t.Errorf("%d clients, want %d (one per ATS)", len(sources), want)
	}
}

// With workday.python set, the Workday client no longer sends through
// httpClient but through the Python worker; the other clients still do.
// The made-up Python path does not exist, so the fetch fails and the fake
// server sees no Workday request.
func TestInitPollSources_WorkdayPythonReplacesTheTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"total": 0, "jobPostings": [], "facets": []}`)
	}))
	t.Cleanup(server.Close)
	transport := &toServer{serverHost: server.Listener.Addr().String()}
	missingPython := filepath.Join(t.TempDir(), "no-python")

	sources, err := initPollSources(&http.Client{Transport: transport}, 0, filepath.Join(t.TempDir(), "none.yaml"), source.JSONLDConfig{}, missingPython)
	if err != nil {
		t.Fatalf("initPollSources: %v", err)
	}
	jobs, err := sources["workday"].Fetch(context.Background(), "acme/wd1/AcmeCareers")
	if jobs != nil || err == nil || !strings.Contains(err.Error(), "workday worker") {
		t.Errorf("Fetch = %v, %v; want nil and a workday worker error", jobs, err)
	}
	if len(transport.bodies) != 0 {
		t.Errorf("%d requests went through httpClient, want 0", len(transport.bodies))
	}

	if _, err := sources["lever"].Fetch(context.Background(), "acme"); len(transport.bodies) != 1 {
		t.Errorf("lever: %d requests through httpClient (err %v), want 1", len(transport.bodies), err)
	}
}

// The check of a new board on the page /companies sends as the poll does:
// with its pause, and Workday through the Python worker. The made-up Python
// path does not exist, so no request leaves the test.
func TestInitBoardReader_SendsAsThePollDoes(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := "poll:\n  request_delay: 3s\nworkday:\n  python: " + filepath.Join(t.TempDir(), "no-python") + "\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	reader, err := initBoardReader(configPath)
	if err != nil {
		t.Fatalf("initBoardReader: %v", err)
	}

	if want := source.NewRequestPacer(3 * time.Second); *reader.Pacer != *want {
		t.Errorf("pacer = %+v, want the poll's 3s", *reader.Pacer)
	}
	if reader.FetchTimeout != poller.DefaultFetchTimeout {
		t.Errorf("FetchTimeout = %v, want the poll's default", reader.FetchTimeout)
	}
	if want := len(store.KnownATS()); len(reader.Sources) != want {
		t.Errorf("%d clients, want %d: one per board type of the form", len(reader.Sources), want)
	}
	_, err = reader.Read(t.Context(), "workday", "acme/wd1/AcmeCareers")
	if err == nil || !strings.Contains(err.Error(), "workday worker") {
		t.Errorf("a Workday check: err = %v, want a workday worker error", err)
	}
}
