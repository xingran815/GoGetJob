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
}

type Source interface {
	Name() string
	Fetch(ctx context.Context, slug string) ([]Job, error)
}
