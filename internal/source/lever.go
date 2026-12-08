package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Lever's public postings API (no auth needed):
//
//	GET https://api.lever.co/v0/postings/{slug}?mode=json
//
// It returns a JSON array of published postings, all in one response (no
// paging; Palantir's 305 jobs are ~6 MB). Unknown boards answer 404 with
// {"ok":false,"error":"Document not found"}. Boards hosted in the EU live on
// api.eu.lever.co instead, and the global host answers 404 for them, so
// Fetch tries the EU host after a 404.

// leverFetchTimeout is the deadline for one Fetch, both hosts together. The
// default HTTP client gets the same timeout, so it does not cut in first.
const leverFetchTimeout = 30 * time.Second

type leverList struct {
	Text    string `json:"text"`    // section heading, e.g. "What We Require"
	Content string `json:"content"` // HTML, usually <li> items
}

type leverCategories struct {
	Location     string   `json:"location"`
	AllLocations []string `json:"allLocations"`
	Department   string   `json:"department"`
	Team         string   `json:"team"`
	Commitment   string   `json:"commitment"` // "Full-time", "Internship", ...; becomes Job.EmploymentType
}

type leverSalaryRange struct {
	Currency string  `json:"currency"`
	Interval string  `json:"interval"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
}

type leverJob struct {
	ID               string            `json:"id"`
	Text             string            `json:"text"` // the job title
	Categories       leverCategories   `json:"categories"`
	Country          string            `json:"country"`       // ISO code of the primary location, e.g. "FR"
	WorkplaceType    string            `json:"workplaceType"` // "onsite", "hybrid", "remote", "unspecified"
	CreatedAt        int64             `json:"createdAt"`     // Unix time in milliseconds
	HostedURL        string            `json:"hostedUrl"`
	ApplyURL         string            `json:"applyUrl"` // kept for the apply agent (Phase 5)
	Description      string            `json:"description"`
	DescriptionPlain string            `json:"descriptionPlain"`
	Lists            []leverList       `json:"lists"`
	Additional       string            `json:"additional"`
	AdditionalPlain  string            `json:"additionalPlain"`
	SalaryRange      *leverSalaryRange `json:"salaryRange"` // rare (1 of 441 sampled jobs); may be null
}

// Lever fetches jobs from Lever job boards. It follows the Greenhouse client.
type Lever struct {
	httpClient   *http.Client
	baseURL      string // global host
	euBaseURL    string // EU host, tried when the global host answers 404
	maxBodyBytes int64
}

// compile-time interface checks: ensure Lever implements Source and SlowSource
var _ Source = (*Lever)(nil)
var _ SlowSource = (*Lever)(nil)

// NewLever returns a Lever client. A nil httpClient gets one with a
// timeout of leverFetchTimeout; maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewLever(httpClient *http.Client, maxBodyBytes int64) *Lever {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: leverFetchTimeout}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &Lever{
		httpClient:   httpClient,
		baseURL:      "https://api.lever.co",
		euBaseURL:    "https://api.eu.lever.co",
		maxBodyBytes: maxBodyBytes,
	}
}

// Name returns "lever", the companies.ats value for this source.
func (l *Lever) Name() string {
	return "lever"
}

// FetchTimeout is the deadline for fetching one board: longer than the
// poll's default, because a large board is one slow ~1 MB answer.
func (l *Lever) FetchTimeout() time.Duration {
	return leverFetchTimeout
}

// Fetch returns all published jobs on the given Lever board. Like the other
// sources, any failure returns a nil slice and an error, and an empty board
// returns an empty slice and nil, so the poller can tell the two apart.
//
// A board missing on the global host (404) is looked up on the EU host;
// only when both answer 404 is the result ErrNotFound. Any other failure
// on the global host is returned as is: it says nothing about the EU host.
func (l *Lever) Fetch(ctx context.Context, slug string) ([]Job, error) {
	jobs, err := l.fetchFrom(ctx, l.baseURL, slug)
	if errors.Is(err, ErrNotFound) {
		return l.fetchFrom(ctx, l.euBaseURL, slug)
	}
	return jobs, err
}

// fetchFrom fetches the board from one Lever host (baseURL).
func (l *Lever) fetchFrom(ctx context.Context, baseURL, slug string) ([]Job, error) {
	boardURL := baseURL + "/v0/postings/" + url.PathEscape(slug) + "?mode=json"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, boardURL, nil)
	if err != nil {
		return nil, fmt.Errorf("lever %s: build request: %w", slug, err)
	}
	req.Header.Set("User-Agent", userAgent)

	if err := WaitBeforeRequest(ctx); err != nil {
		return nil, fmt.Errorf("lever %s: %w", slug, err)
	}
	resp, err := l.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("lever %s: fetch jobs: %w", slug, err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("lever %s: %s: status %d (%s): %w", slug, req.URL.Host, statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case http.StatusNotFound:
		return nil, fmt.Errorf("lever %s: %s: status %d: %w", slug, req.URL.Host, statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return nil, fmt.Errorf("lever %s: unexpected status %d", slug, statusCode)
	}

	var lj []leverJob
	if err := decodeBody(resp.Body, &lj, l.maxBodyBytes); err != nil {
		return nil, fmt.Errorf("lever %s: %w", slug, err)
	}

	jobs := make([]Job, 0, len(lj)) // non-nil even when empty
	for _, j := range lj {
		jobs = append(jobs, j.toJob())
	}
	return jobs, nil
}

// toJob converts one Lever posting to our Job.
func (lj leverJob) toJob() Job {
	// Offices: allLocations (falls back to the single location), trimmed,
	// no repeats, no empty names.
	names := lj.Categories.AllLocations
	if len(names) == 0 {
		names = []string{lj.Categories.Location}
	}
	var offices []string
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(offices, n) {
			offices = append(offices, n)
		}
	}
	// Lever gives one country code, for the primary (first) location.
	// "Warsaw" becomes "Warsaw, PL"; "Remote - US" already has it.
	if cc := strings.TrimSpace(lj.Country); cc != "" && len(offices) > 0 && !hasWord(offices[0], cc) {
		offices[0] += ", " + cc
	}

	location := strings.Join(offices, "; ")
	var suffix string
	switch lj.WorkplaceType {
	case "remote":
		suffix = "Remote"
	case "hybrid":
		suffix = "Hybrid"
	case "onsite":
		suffix = "Onsite"
	} // "unspecified" or missing adds nothing (unknown)
	if suffix != "" && !strings.Contains(strings.ToLower(location), strings.ToLower(suffix)) {
		if location == "" {
			location = suffix
		} else {
			location += "; " + suffix
		}
	}

	var depts []string
	for _, d := range []string{lj.Categories.Department, lj.Categories.Team} {
		if d = strings.TrimSpace(d); d != "" && !slices.Contains(depts, d) {
			depts = append(depts, d)
		}
	}

	var postedAt string
	if lj.CreatedAt > 0 {
		postedAt = time.UnixMilli(lj.CreatedAt).UTC().Format(time.RFC3339)
	}

	return Job{
		SourceJobID: lj.ID,
		Title:       strings.TrimSpace(lj.Text),
		Location:    location,
		Departments: depts,
		Offices:     offices,
		URL:         lj.HostedURL,
		Description: lj.fullDescription(),
		PostedAt:    postedAt,

		EmploymentType: strings.TrimSpace(lj.Categories.Commitment),
	}
}

// fullDescription joins the three parts of a Lever posting into plain text:
// the description, every list section (heading + "• " items), and the
// closing "additional" text. The lists hold the requirements ("What We
// Require"); they are NOT part of descriptionPlain, so leaving them out
// would hide them from matching. Sections are separated by a blank line.
func (lj leverJob) fullDescription() string {
	var parts []string
	add := func(plain, html string) {
		text := cleanLines(plain)
		if text == "" {
			text = htmlToLines(html) // some postings have HTML but no plain text
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	add(lj.DescriptionPlain, lj.Description)
	for _, l := range lj.Lists {
		heading := strings.TrimSpace(l.Text)
		body := htmlToLines(l.Content)
		switch {
		case heading != "" && body != "":
			parts = append(parts, heading+"\n"+body)
		case heading != "":
			parts = append(parts, heading)
		case body != "":
			parts = append(parts, body)
		}
	}
	add(lj.AdditionalPlain, lj.Additional)
	return strings.Join(parts, "\n\n")
}

// hasWord reports whether word appears in s as a whole word (split on
// anything that isn't a letter or digit), so "US" matches "Remote - US"
// but not "Austin".
func hasWord(s, word string) bool {
	return slices.Contains(strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), word)
}
