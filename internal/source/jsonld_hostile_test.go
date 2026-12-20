package source

// What a hostile site can send to the JSON-LD client (security check of #100:
// `gogetjob discover` reads boards from lists that strangers wrote).

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// With a loop inside a loop, one page of 2 MB took more than a minute, and no deadline
// ends a loop. Linear, it takes well below a second.
func TestJSONLDPosting_ManyNamesAreReadQuickly(t *testing.T) {
	const count = 150_000
	var posting jsonLDJobPosting
	for i := range count {
		posting.OccupationalCategory = append(posting.OccupationalCategory, fmt.Sprintf("c%d", i))
		posting.JobLocation = append(posting.JobLocation, jsonLDPlace{Text: fmt.Sprintf("Sampleton %d", i)})
		posting.JobLocationType = append(posting.JobLocationType, "TELECOMMUTE")
	}

	done := make(chan Job, 1)
	go func() { done <- posting.toJob() }()
	select {
	case job := <-done:
		if len(job.Departments) != count || len(job.Offices) != count {
			t.Errorf("%d departments and %d offices, want %d each", len(job.Departments), len(job.Offices), count)
		}
	case <-time.After(30 * time.Second): // the race detector is slow
		t.Fatal("one posting still takes time after 30 s")
	}
}

// A list can name a page URL with the start of a terminal command in it.
func TestJSONLDFetch_AHostilePageURLIsCleanInErrorsAndLog(t *testing.T) {
	logged := jlCaptureLog(t)
	s := newJLSite(t)
	hostilePath := "/jobs/a?x=\u009b31m\u202e" + strings.Repeat("y", 5000)
	s.handle("/list", jlXML(jlURLSet(s.url(hostilePath))))
	s.handle(hostilePath, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	j := newJL(s, 0, JSONLDConfig{CacheDir: t.TempDir()}, &jlClock{jlStart})

	var errs string
	for range jsonLDFailuresBeforeNoJob {
		_, err := j.Fetch(t.Context(), s.url("/list"))
		errs += fmt.Sprintln(err)
	}
	for name, text := range map[string]string{"log": logged.String(), "errors": errs} {
		if !strings.Contains(text, "/jobs/a?x=") {
			t.Errorf("the %s do not name the page:\n%.1000s", name, text)
		}
		if strings.ContainsAny(text, "\u009b\u202e") || strings.Contains(text, strings.Repeat("y", 501)) {
			t.Errorf("the %s hold the raw URL:\n%.1000q", name, text)
		}
	}
}
