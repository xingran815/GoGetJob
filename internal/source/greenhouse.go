package source

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ghName struct {
	Name string `json:"name"`
}
type ghOffice struct {
	Name     string `json:"name"`
	Location string `json:"location"`
}
type ghJob struct {
	AbsoluteURL    string     `json:"absolute_url"`
	Title          string     `json:"title"`
	Location       ghName     `json:"location"`
	ID             int64      `json:"id"`
	Content        string     `json:"content"`
	FirstPublished string     `json:"first_published"`
	Departments    []ghName   `json:"departments"`
	Offices        []ghOffice `json:"offices"`
}
type ghMeta struct {
	Total int `json:"total"`
}
type ghResponse struct {
	Jobs []ghJob `json:"jobs"`
	Meta ghMeta  `json:"meta"`
}

// Greenhouse fetches jobs from Greenhouse job boards. Public API, no auth:
//
//	GET https://boards-api.greenhouse.io/v1/boards/{slug}/jobs?content=true
type Greenhouse struct {
	httpClient   *http.Client
	baseURL      string
	maxBodyBytes int64
}

// compile-time interface check: ensure Greenhouse implements Source
var _ Source = (*Greenhouse)(nil)

// NewGreenhouse returns an initialized Greenhouse client.
// maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewGreenhouse(httpClient *http.Client, maxBodyBytes int64) *Greenhouse {
	if httpClient == nil {
		// initialize httpclient with a timeout of 10 seconds
		httpClient = &http.Client{
			Timeout: 10 * time.Second,
		}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &Greenhouse{
		httpClient:   httpClient,
		baseURL:      "https://boards-api.greenhouse.io",
		maxBodyBytes: maxBodyBytes,
	}
}

// Name returns "greenhouse", the companies.ats value for this source.
func (g *Greenhouse) Name() string {
	return "greenhouse"
}

// Fetch returns all open jobs on the given Greenhouse board.
// Any failure (network, non-200 status, bad JSON) returns a nil slice and an
// error, so the caller can tell "fetch failed" apart from "board is empty".
func (g *Greenhouse) Fetch(ctx context.Context, slug string) ([]Job, error) {
	jobURL := g.baseURL + "/v1/boards/" + url.PathEscape(slug) + "/jobs?content=true"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jobURL, nil)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s: build request: %w", slug, err)
	}
	req.Header.Set("User-Agent", userAgent)

	if err := WaitBeforeRequest(ctx); err != nil {
		return nil, fmt.Errorf("greenhouse %s: %w", slug, err)
	}
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s: fetch jobs: %w", slug, err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("greenhouse %s: status %d (%s): %w", slug, statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case http.StatusNotFound:
		return nil, fmt.Errorf("greenhouse %s: status %d: %w", slug, statusCode, ErrNotFound)
	case http.StatusOK:
		// continue processing
	default:
		return nil, fmt.Errorf("greenhouse %s: unexpected status %d", slug, statusCode)
	}

	var ghResp ghResponse
	// convert json object to greenhouse object
	if err := decodeBody(resp.Body, &ghResp, g.maxBodyBytes); err != nil {
		return nil, fmt.Errorf("greenhouse %s: %w", slug, err)
	}

	jobs := make([]Job, len(ghResp.Jobs))
	// Convert ghJob to Job
	for i, gj := range ghResp.Jobs {
		jobs[i].SourceJobID = strconv.FormatInt(gj.ID, 10)
		jobs[i].Title = strings.TrimSpace(gj.Title)
		jobs[i].Location = strings.TrimSpace(gj.Location.Name)
		jobs[i].URL = gj.AbsoluteURL
		jobs[i].Description = htmlToText(gj.Content)
		jobs[i].PostedAt = gj.FirstPublished
		for _, dept := range gj.Departments {
			jobs[i].Departments = append(jobs[i].Departments, strings.TrimSpace(dept.Name))
		}
		for _, office := range gj.Offices {
			jobs[i].Offices = append(jobs[i].Offices, strings.TrimSpace(office.Name))
		}
	}

	return jobs, nil
}
