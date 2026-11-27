package source

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// setMaxBodyBytes lowers the body limit for one test and restores it after.
// Tests that call it must not run in parallel (they share maxBodyBytes).
func setMaxBodyBytes(t *testing.T, n int64) {
	t.Helper()
	old := maxBodyBytes
	maxBodyBytes = n
	t.Cleanup(func() { maxBodyBytes = old })
}

func TestDecodeBody(t *testing.T) {
	setMaxBodyBytes(t, 10)

	tests := []struct {
		name    string
		body    string
		wantErr string // "" means no error
	}{
		{name: "under the limit", body: `{"a":1}`},
		{name: "exactly the limit", body: `{"a":1234}`}, // 10 bytes
		{name: "one byte over", body: `{"a":12345}`, wantErr: "larger than 10 bytes"},
		{name: "bad json", body: `{"a":`, wantErr: "decode json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v map[string]int
			err := decodeBody(strings.NewReader(tt.body), &v)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("decodeBody: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// An oversized body is a failed fetch: nil jobs and an error, so the poller
// delists nothing.
func TestFetch_BodyTooLarge(t *testing.T) {
	setMaxBodyBytes(t, 50)
	big := `{"jobs":[],"padding":"` + strings.Repeat("x", 100) + `"}`
	handler := func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(big)) }

	sources := []Source{newFakeGreenhouse(t, handler), newFakeAshby(t, handler)}
	for _, src := range sources {
		t.Run(src.Name(), func(t *testing.T) {
			jobs, err := src.Fetch(context.Background(), "acme")
			if err == nil || !strings.Contains(err.Error(), "larger than 50 bytes") {
				t.Fatalf("err = %v, want a body-too-large error", err)
			}
			if jobs != nil {
				t.Errorf("jobs = %v, want nil on failure", jobs)
			}
		})
	}
}
