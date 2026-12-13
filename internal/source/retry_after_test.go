package source

// Rule these tests check (issue #29, part E): every client that turns a
// 429 into ErrRateLimited puts the Retry-After header into the error text,
// or says that there is none. It is only logged; nothing waits for it.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// answer429 answers 429, with a Retry-After header when retryAfter is set.
func answer429(retryAfter string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}
}

// rateLimitedClients runs each client against a server whose request
// answers with handler, and returns the Fetch error.
var rateLimitedClients = []struct {
	name  string
	fetch func(t *testing.T, handler http.HandlerFunc) error
}{
	{"greenhouse", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakeGreenhouse(t, handler).Fetch(context.Background(), "acme")
		return err
	}},
	{"ashby", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakeAshby(t, handler).Fetch(context.Background(), "acme")
		return err
	}},
	{"lever", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakeLever(t, handler).Fetch(context.Background(), "acme")
		return err
	}},
	{"personio", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakePersonio(t, handler, nil).Fetch(context.Background(), "acme")
		return err
	}},
	{"smartrecruiters list", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakeSR(t, handler, nil).Fetch(context.Background(), "acme")
		return err
	}},
	{"smartrecruiters careers check", func(t *testing.T, handler http.HandlerFunc) error {
		_, err := newFakeSR(t, nil, handler).Fetch(context.Background(), "acme") // nil api = an empty list
		return err
	}},
	{"workday", func(t *testing.T, handler http.HandlerFunc) error {
		client, _ := newTestWorkday(t, handler)
		_, err := client.Fetch(context.Background(), "acme/wd1/AcmeCareers")
		return err
	}},
	{"jsonld list", func(t *testing.T, handler http.HandlerFunc) error {
		s := newJLSite(t)
		s.handle("/list", handler)
		_, err := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart}).Fetch(context.Background(), s.url("/list"))
		return err
	}},
	{"jsonld job page", func(t *testing.T, handler http.HandlerFunc) error {
		s := newJLSite(t)
		s.serveBoard("/list", "/jobs/a", "/jobs/b")
		s.handle("/jobs/b", handler)
		_, err := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart}).Fetch(context.Background(), s.url("/list"))
		return err
	}},
}

func TestFetch_RateLimitedNamesRetryAfter(t *testing.T) {
	for _, client := range rateLimitedClients {
		for _, tt := range []struct{ name, header, want string }{
			{"with Retry-After", "120", `Retry-After "120"`},
			{"without Retry-After", "", "no Retry-After"},
		} {
			t.Run(client.name+": "+tt.name, func(t *testing.T) {
				err := client.fetch(t, answer429(tt.header))
				if !errors.Is(err, ErrRateLimited) {
					t.Fatalf("err = %v, want ErrRateLimited", err)
				}
				if !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err = %q, want it to contain %q", err, tt.want)
				}
			})
		}
	}
}

// A JSON-LD board whose earlier page failed for another reason still names
// the 429 that stopped the loop, not only the first failure.
func TestJSONLDFetch_RateLimitedAfterAFailedPageNamesRetryAfter(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b", "/jobs/c")
	s.handle("/jobs/a", jlStatus(http.StatusInternalServerError))
	s.handle("/jobs/b", answer429("60"))

	_, err := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart}).Fetch(context.Background(), s.url("/list"))
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	for _, want := range []string{"1 of 1 page reads failed, first: " + s.url("/jobs/a") + ": unexpected status 500", s.url("/jobs/b") + `: status 429 (Retry-After "60")`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	if strings.Count(err.Error(), "rate limited") != 1 {
		t.Errorf("err = %q, want \"rate limited\" once", err)
	}
}

// A 429 while refreshing a board whose every page has an entry gives the
// whole board and no error, so the 429 is logged instead.
func TestJSONLDFetch_RateLimitedDuringRefreshIsLogged(t *testing.T) {
	s := newJLSite(t)
	s.serveBoard("/list", "/jobs/a", "/jobs/b")
	dir := t.TempDir()
	clock := &jlClock{jlStart}
	jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))

	s.handle("/jobs/a", answer429("90"))
	clock.t = clock.t.Add(25 * time.Hour) // both entries are old
	captured := jlCaptureLog(t)
	jlOK(t)(newJL(s, 0, JSONLDConfig{CacheDir: dir}, clock).Fetch(context.Background(), s.url("/list")))

	if want := s.url("/jobs/a") + `: status 429 (Retry-After "90")`; !strings.Contains(captured.String(), want) {
		t.Errorf("log = %q, want it to contain %q", captured, want)
	}
}

// The header is the server's text: quoted, and cut short when long.
func TestRetryAfterText(t *testing.T) {
	for _, tt := range []struct {
		name, value, want string
	}{
		{"seconds", "120", `Retry-After "120"`},
		{"HTTP date", "Wed, 21 Oct 2026 07:28:00 GMT", `Retry-After "Wed, 21 Oct 2026 07:28:00 GMT"`},
		{"spaces only", "  ", "no Retry-After"},
		{"control characters are quoted", "1\x1b[2J", `Retry-After "1\x1b[2J"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			header.Set("Retry-After", tt.value)
			if got := retryAfterText(header); got != tt.want {
				t.Errorf("retryAfterText(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
	t.Run("long value is cut", func(t *testing.T) {
		header := http.Header{}
		header.Set("Retry-After", strings.Repeat("9", 1000))
		if got := retryAfterText(header); len(got) > 300 {
			t.Errorf("retryAfterText of 1000 bytes = %d bytes, want it cut short", len(got))
		}
	})
}
