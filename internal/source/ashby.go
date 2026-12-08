package source

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Ashby's public job board API (no auth needed):
//
//	GET https://api.ashbyhq.com/posting-api/job-board/{slug}
//
// Unknown boards answer 404 with the body "Not Found".

type ashbyAddress struct {
	PostalAddress struct {
		AddressCountry string `json:"addressCountry"`
	} `json:"postalAddress"`
}

type ashbyLocation struct {
	Location string        `json:"location"`
	Address  *ashbyAddress `json:"address"` // may be null
}

type ashbyJob struct {
	ID                 string          `json:"id"`
	Title              string          `json:"title"`
	Department         string          `json:"department"`
	Team               string          `json:"team"`
	Location           string          `json:"location"`
	Address            *ashbyAddress   `json:"address"` // may be null
	SecondaryLocations []ashbyLocation `json:"secondaryLocations"`
	PublishedAt        string          `json:"publishedAt"`
	IsListed           bool            `json:"isListed"`
	IsRemote           bool            `json:"isRemote"`       // true for Hybrid too; kept for analysis
	WorkplaceType      string          `json:"workplaceType"`  // "OnSite", "Hybrid", "Remote", or "" (missing)
	EmploymentType     string          `json:"employmentType"` // "FullTime", "PartTime", "Contract", "Intern", ...
	JobURL             string          `json:"jobUrl"`
	DescriptionHTML    string          `json:"descriptionHtml"`
	DescriptionPlain   string          `json:"descriptionPlain"`
}

type ashbyResponse struct {
	Jobs []ashbyJob `json:"jobs"`
}

// Ashby fetches jobs from Ashby job boards. It follows the Greenhouse client.
type Ashby struct {
	httpClient   *http.Client
	baseURL      string
	maxBodyBytes int64
}

// compile-time interface check: ensure Ashby implements Source
var _ Source = (*Ashby)(nil)

// NewAshby returns an Ashby client. A nil httpClient gets one with a
// 10 second timeout; maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewAshby(httpClient *http.Client, maxBodyBytes int64) *Ashby {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &Ashby{
		httpClient:   httpClient,
		baseURL:      "https://api.ashbyhq.com",
		maxBodyBytes: maxBodyBytes,
	}
}

// Name returns "ashby", the companies.ats value for this source.
func (a *Ashby) Name() string {
	return "ashby"
}

// Fetch returns all listed jobs on the given Ashby board. Like Greenhouse,
// any failure returns a nil slice and an error, and an empty board returns
// an empty slice and nil, so the poller can tell the two apart.
func (a *Ashby) Fetch(ctx context.Context, slug string) ([]Job, error) {
	boardURL := a.baseURL + "/posting-api/job-board/" + url.PathEscape(slug)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, boardURL, nil)
	if err != nil {
		return nil, fmt.Errorf("ashby %s: build request: %w", slug, err)
	}
	req.Header.Set("User-Agent", userAgent)

	if err := WaitBeforeRequest(ctx); err != nil {
		return nil, fmt.Errorf("ashby %s: %w", slug, err)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ashby %s: fetch jobs: %w", slug, err)
	}
	defer resp.Body.Close()

	switch statusCode := resp.StatusCode; statusCode {
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("ashby %s: status %d (%s): %w", slug, statusCode, retryAfterText(resp.Header), ErrRateLimited)
	case http.StatusNotFound:
		return nil, fmt.Errorf("ashby %s: status %d: %w", slug, statusCode, ErrNotFound)
	case http.StatusOK:
		// continue
	default:
		return nil, fmt.Errorf("ashby %s: unexpected status %d", slug, statusCode)
	}

	var ar ashbyResponse
	if err := decodeBody(resp.Body, &ar, a.maxBodyBytes); err != nil {
		return nil, fmt.Errorf("ashby %s: %w", slug, err)
	}

	// Unlisted jobs are kept too, with Hidden=true: keep all data.
	jobs := make([]Job, 0, len(ar.Jobs)) // non-nil even when empty
	for _, aj := range ar.Jobs {
		jobs = append(jobs, aj.toJob())
	}
	return jobs, nil
}

// toJob converts one Ashby job to our Job.
func (aj ashbyJob) toJob() Job {
	// Offices: primary location first, then the secondary ones, no repeats
	// and no empty names (Ashby may send an empty primary location).
	all := append([]ashbyLocation{{Location: aj.Location, Address: aj.Address}}, aj.SecondaryLocations...)
	var offices []string
	for _, l := range all {
		if name := locationName(l.Location, l.Address); name != "" && !slices.Contains(offices, name) {
			offices = append(offices, name)
		}
	}

	// Suffix from workplaceType, not isRemote: Ashby sets isRemote=true for
	// Hybrid jobs too. A missing workplaceType adds nothing (unknown).
	location := strings.Join(offices, "; ")
	var suffix string
	switch aj.WorkplaceType {
	case "Remote", "Hybrid":
		suffix = aj.WorkplaceType
	case "OnSite":
		suffix = "Onsite"
	}
	if suffix != "" && !strings.Contains(strings.ToLower(location), strings.ToLower(suffix)) {
		if location == "" {
			location = suffix
		} else {
			location += "; " + suffix
		}
	}

	var depts []string
	for _, d := range []string{aj.Department, aj.Team} {
		if d = strings.TrimSpace(d); d != "" && !slices.Contains(depts, d) {
			depts = append(depts, d)
		}
	}

	desc := strings.TrimSpace(aj.DescriptionPlain)
	if desc == "" {
		desc = htmlToText(aj.DescriptionHTML)
	}

	return Job{
		SourceJobID: aj.ID,
		Title:       strings.TrimSpace(aj.Title),
		Location:    location,
		Departments: depts,
		Offices:     offices,
		URL:         aj.JobURL,
		Description: desc,
		PostedAt:    aj.PublishedAt,
		Hidden:      !aj.IsListed,

		EmploymentType: strings.TrimSpace(aj.EmploymentType),
	}
}

// locationName returns Ashby's location name, with the address's country
// added when the name doesn't already mention it ("Munich" becomes
// "Munich, Germany"). Phase 2's location filter needs the country.
func locationName(name string, addr *ashbyAddress) string {
	name = strings.TrimSpace(name)
	if addr == nil {
		return name
	}
	country := strings.TrimSpace(addr.PostalAddress.AddressCountry)
	if country == "" || strings.Contains(strings.ToLower(name), strings.ToLower(country)) {
		return name
	}
	if name == "" {
		return country
	}
	return name + ", " + country
}
