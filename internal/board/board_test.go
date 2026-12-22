package board

// Rules of a board check (issue #75):
//
//	few requests: the first page, or the list without its job pages
//	the first 429 ends it, and every failure is an error
//	a board gets the deadline that the poll gives it
//	a slug has one spelling, so one board cannot be added twice
//
// The boards here are fakes. `company add` tests the JSON-LD list in full
// (cmd/gogetjob/company_test.go).

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"gogetjob/internal/source"
)

// plainBoard is a source that can only fetch.
type plainBoard struct {
	jobs []source.Job
	err  error
}

func (plainBoard) Name() string { return "greenhouse" }

func (board plainBoard) Fetch(context.Context, string) ([]source.Job, error) {
	return board.jobs, board.err
}

// countedBoard knows the number of its jobs. A Fetch would be the mistake.
type countedBoard struct{ plainBoard }

func (countedBoard) CountJobs(context.Context, string) (int, error) { return 300, nil }

// listedBoard has a list of job pages, as JSON-LD. A Fetch would be the mistake.
type listedBoard struct {
	plainBoard
	jobURLs []string
}

func (board listedBoard) ListJobURLs(context.Context, string) ([]string, error) {
	return board.jobURLs, nil
}

func TestRead_CountsWithTheCheapestWayOfTheClient(t *testing.T) {
	noFetch := plainBoard{err: errors.New("test: Fetch must not be called")}
	const listURL = "https://jobs.example.com/careers" // made up
	tests := []struct {
		name   string
		client source.Source
		want   Reading
	}{
		{"only Fetch", plainBoard{jobs: make([]source.Job, 7)}, Reading{JobCount: 7}},
		{"only Fetch, no job", plainBoard{}, Reading{}},
		{"a client that can count", countedBoard{noFetch}, Reading{JobCount: 300}},
		{"a list of job pages", listedBoard{noFetch, []string{listURL + "/1", listURL + "/2"}}, Reading{JobCount: 2, FirstJobURL: listURL + "/1"}},
		{"a list that names only itself", listedBoard{noFetch, []string{listURL}}, Reading{JobCount: 1, FirstJobURL: listURL, NamesOnlyItsOwnPage: true}},
		{"a list without job pages", listedBoard{noFetch, nil}, Reading{IsListWithoutJobURLs: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sources := map[string]source.Source{"greenhouse": tt.client}
			got, err := Reader{Sources: sources}.Read(context.Background(), "greenhouse", listURL)
			if err != nil || got != tt.want {
				t.Errorf("Read = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestRead_FailureIsAnError(t *testing.T) {
	reader := Reader{Sources: map[string]source.Source{"greenhouse": plainBoard{err: source.ErrRateLimited}}}
	if _, err := reader.Read(context.Background(), "greenhouse", "acme"); !errors.Is(err, source.ErrRateLimited) {
		t.Errorf("err = %v, want the 429", err)
	}
	if _, err := reader.Read(context.Background(), "lever", "acme"); err == nil {
		t.Error("an ats without a client: err = nil, want an error")
	}
}

// silentBoard never answers.
type silentBoard struct{ plainBoard }

func (silentBoard) Fetch(ctx context.Context, _ string) ([]source.Job, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// slowBoard names its own deadline, longer than the poll's.
type slowBoard struct{ silentBoard }

func (slowBoard) FetchTimeout() time.Duration { return 30 * time.Second }

// A board too slow for the poll would be saved and then fail every poll.
func TestRead_GivesAFetchTheDeadlineOfThePoll(t *testing.T) {
	tests := []struct {
		name   string
		client source.Source
		want   time.Duration
	}{
		{"the poll's fetch timeout", silentBoard{}, 8 * time.Second},
		{"a slow client: its own, as in the poll", slowBoard{}, 30 * time.Second},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			reader := Reader{Sources: map[string]source.Source{"greenhouse": tt.client}, FetchTimeout: 8 * time.Second}
			start := time.Now()
			_, err := reader.Read(t.Context(), "greenhouse", "acme")
			if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took != tt.want {
				t.Errorf("%s: err = %v after %v, want a timeout after %v", tt.name, err, took, tt.want)
			}
		})
	}
}

func TestCleanSlug(t *testing.T) {
	tests := []struct{ ats, slug, want string }{
		// --- the host name in lowercase ---
		{"personio", "Acme", "acme"},
		{"workday", "Acme/WD1/AcmeCareers", "acme/wd1/AcmeCareers"},
		// --- not a host name: upper and lower case can be two boards ---
		{"greenhouse", "Acme", "Acme"},
		{"smartrecruiters", "AcmeGroup", "AcmeGroup"},
		{"jsonld", "https://www.example.com/Careers#/Jobs", "https://www.example.com/Careers#/Jobs"},
		// --- a slug of the wrong form: CheckSlug says what is wrong ---
		{"workday", "AcmeCareers", "AcmeCareers"},
		{"workday", "", ""},
	}
	for _, tt := range tests {
		if got := CleanSlug(tt.ats, tt.slug); got != tt.want {
			t.Errorf("CleanSlug(%q, %q) = %q, want %q", tt.ats, tt.slug, got, tt.want)
		}
	}
}

// A slug with a "#filter" and a trailing slash still count as the list's
// own page.
func TestNamesOnlyItsOwnPage(t *testing.T) {
	tests := []struct {
		name    string
		slug    string
		jobURLs []string
		want    bool
	}{
		{"the home page lists itself", "https://www.example.com/", []string{"https://www.example.com/"}, true},
		{"the same page without the last slash", "https://www.example.com/careers/", []string{"https://www.example.com/careers"}, true},
		{"the slug's filter is not part of the page", "https://www.example.com/careers#/careers", []string{"https://www.example.com/careers"}, true},
		{"a job page", "https://www.example.com/careers", []string{"https://www.example.com/careers/job/1"}, false},
		{"its own page and a job page", "https://www.example.com/careers", []string{"https://www.example.com/careers", "https://www.example.com/careers/job/1"}, false},
	}
	for _, tt := range tests {
		if got := namesOnlyItsOwnPage(tt.slug, tt.jobURLs); got != tt.want {
			t.Errorf("%s: namesOnlyItsOwnPage(%q, %q) = %t, want %t", tt.name, tt.slug, tt.jobURLs, got, tt.want)
		}
	}
}
