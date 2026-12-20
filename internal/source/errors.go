package source

import (
	"errors"
	"net/http"
	"strings"
)

// Sentinel errors: fixed error values that callers check with errors.Is,
// no matter how much context was wrapped around them with fmt.Errorf("...: %w").
//
// Every Source (Greenhouse now, Lever and Ashby later) returns these, so the
// poller handles all ATSs the same way:
//
//	errors.Is(err, ErrNotFound)    → slug is wrong; don't retry, flag the company
//	                                 (later: ATS auto-detection tries the next ATS)
//	errors.Is(err, ErrRateLimited) → too many requests; back off, retry next run
//	anything else                  → normal failure; consecutive_failures++

var (
	// ErrNotFound means the board doesn't exist (HTTP 404): wrong slug or wrong ATS.
	ErrNotFound = errors.New("board not found")

	// ErrRateLimited means the ATS asked us to slow down (HTTP 429).
	ErrRateLimited = errors.New("rate limited")

	// ErrAfterFirstPage stands beside the error of a list request that was sent
	// after the first page of the board had answered (Workday, SmartRecruiters):
	// the board exists, so an ErrNotFound beside it is only about that request.
	ErrAfterFirstPage = errors.New("after the first page")
)

// retryAfterText says what a 429 answer asked for in its Retry-After header
// (how long to wait), for the error text. It is only logged; nothing waits
// for it.
//
//	Retry-After: 120   →  `Retry-After "120"`
//	no header          →  "no Retry-After"
func retryAfterText(header http.Header) string {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return "no Retry-After"
	}
	return "Retry-After " + quoteSiteText(value) // the server wrote it: quoted and cut short
}
