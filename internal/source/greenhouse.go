package source

import (
	"context"
	"encoding/json"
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

type Greenhouse struct {
	httpClient *http.Client
	baseURL    string
}

// compile-time interface check: ensure Greenhouse implements Source
var _ Source = (*Greenhouse)(nil)

// add a constructor for Greenhouse, initialize baseURL and httpClient
func NewGreenhouse(httpClient *http.Client) *Greenhouse {
	if httpClient == nil {
		// initialize httpclient with a timeout of 10 seconds
		httpClient = &http.Client{
			Timeout: 10 * time.Second,
		}
	}
	return &Greenhouse{
		httpClient: httpClient,
		baseURL:    "https://boards-api.greenhouse.io",
	}
}

func (g *Greenhouse) Name() string {
	return "greenhouse"
}

// Fetch returns all open jobs on the given Greenhouse board.
// Any failure (network, non-200 status, bad JSON) returns a nil slice and an
// error, so the caller can tell "fetch failed" apart from "board is empty".
func (g *Greenhouse) Fetch(ctx context.Context, slug string) ([]Job, error) {
	jobURL := g.baseURL + "/v1/boards/" + url.PathEscape(slug) + "/jobs?content=true"

	req, err := http.NewRequestWithContext(ctx, "GET", jobURL, nil)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s request error: %w", slug, err)
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s response error: %w", slug, err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d, rate limited", slug, statusCode)
	case http.StatusNotFound:
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d, board not found", slug, statusCode)
	case http.StatusOK:
		// continue processing
	default:
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d", slug, statusCode)
	}

	var ghResp ghResponse
	// convert json object to greenhouse object
	err = json.NewDecoder(resp.Body).Decode(&ghResp)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s: decode error: %w", slug, err)
	}

	jobs := make([]Job, len(ghResp.Jobs))
	// Convert ghJob to Job
	for i, gj := range ghResp.Jobs {
		jobs[i].SourceJobID = strconv.FormatInt(gj.ID, 10)
		jobs[i].Title = gj.Title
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
