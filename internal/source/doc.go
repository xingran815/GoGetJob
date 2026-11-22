// Package source fetches job postings from applicant tracking systems (ATS).
//
// YOUR TASK (owner):
//
//  1. In source.go, define:
//     - a Job struct: SourceJobID, Title, Location, URL, Description, ...
//     - the Source interface:
//     type Source interface {
//     Name() string
//     Fetch(ctx context.Context, slug string) ([]Job, error)
//     }
//
//  2. In greenhouse.go, implement Source for Greenhouse.
//     Public API (no auth needed):
//     GET https://boards-api.greenhouse.io/v1/boards/{slug}/jobs?content=true
//     Try it first:  curl -s ".../boards/togetherai/jobs?content=true" | head -c 2000
//
//  3. In greenhouse_test.go, test it with net/http/httptest so tests
//     never hit the real network.

package source
