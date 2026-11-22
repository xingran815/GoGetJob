package source

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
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

func (g *Greenhouse) Fetch(ctx context.Context, slug string) ([]Job, error) {
	jobURL := g.baseURL + "/v1/boards/" + slug + "/jobs?content=true"

	req, err := http.NewRequestWithContext(ctx, "GET", jobURL, nil)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s request error: %w", slug, err)
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s response error: %w", slug, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d, rate limited.", slug, resp.StatusCode)
	} else if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d, site not found.", slug, resp.StatusCode)
	} else if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("greenhouse %s: fetch jobs error with status %d", slug, resp.StatusCode)
	}

	var ghResp ghResponse
	err = json.NewDecoder(resp.Body).Decode(&ghResp)
	if err != nil {
		return nil, fmt.Errorf("greenhouse %s: decode error: %w", slug, err)
	}

	jobs := make([]Job, len(ghResp.Jobs))
	// Convert ghJob to Job
	for i, _ghJob := range ghResp.Jobs {
		jobs[i].SourceJobID = strconv.FormatInt(_ghJob.ID, 10)
		jobs[i].Title = _ghJob.Title
		jobs[i].Location = strings.TrimSpace(_ghJob.Location.Name)
		jobs[i].URL = _ghJob.AbsoluteURL
		jobs[i].Description = html.UnescapeString(_ghJob.Content)
		jobs[i].PostedAt = _ghJob.FirstPublished
		for _, dept := range _ghJob.Departments {
			jobs[i].Departments = append(jobs[i].Departments, strings.TrimSpace(dept.Name))
		}
		for _, office := range _ghJob.Offices {
			jobs[i].Offices = append(jobs[i].Offices, strings.TrimSpace(office.Name))
		}
	}

	return jobs, nil
}
