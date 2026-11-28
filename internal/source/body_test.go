package source

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestDecodeBody(t *testing.T) {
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
			err := decodeBody(strings.NewReader(tt.body), &v, 10)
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
	big := `{"jobs":[],"padding":"` + strings.Repeat("x", 100) + `"}`
	handler := func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(big)) }

	gh := newFakeGreenhouse(t, handler)
	gh.maxBodyBytes = 50 // same package, like baseURL in the helpers
	ab := newFakeAshby(t, handler)
	ab.maxBodyBytes = 50

	for _, src := range []Source{gh, ab} {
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
