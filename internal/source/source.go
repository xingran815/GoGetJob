// Package source fetches job postings from applicant tracking systems (ATS).
package source

import "context"

// Job represents a job posting fetched from an applicant tracking system (ATS).
type Job struct {
	SourceJobID string
	Title       string
	Location    string
	Departments []string
	Offices     []string
	URL         string
	Description string
	PostedAt    string
	Hidden      bool // Ashby has non-public jobs; zero value = shown on the board
	// EmploymentType is the ATS's own value, as sent: Lever "Full-time",
	// "Internship"...; Ashby "FullTime", "Contract"... "" = unknown
	// (Greenhouse's job list has none).
	EmploymentType string
}

// Source is one ATS's public job board API.
type Source interface {
	// Name is the ATS name, the same as companies.ats in the DB (e.g. "greenhouse").
	Name() string
	// Fetch returns every job on the board of the company with this slug.
	// Any failure returns (nil, err); an empty board returns (empty, nil).
	// The poller relies on this: only a successful fetch delists jobs.
	Fetch(ctx context.Context, slug string) ([]Job, error)
}
