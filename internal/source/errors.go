package source

import "errors"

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
)
