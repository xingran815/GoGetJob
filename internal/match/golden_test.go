package match

// TestDecideGolden checks the REAL word lists, not just the mechanics:
// every job in the private golden list must get the answer its owner
// labelled. Both files live in the git-ignored profile/ folder, so the
// test is skipped where they are missing (CI, a fresh clone).
//
//   profile/prefilter.yaml         the word lists
//   profile/prefilter-golden.yaml  real jobs, each labelled keep or drop
//
// A failure means: fix a word list, or fix a label. Never the test.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"
)

// profileDir is the repo's profile/ folder, seen from this package.
var profileDir = filepath.Join("..", "..", "profile")

// goldenJob is one labelled job in profile/prefilter-golden.yaml.
type goldenJob struct {
	Title       string   `yaml:"title"`
	Departments []string `yaml:"departments"` // optional
	Location    string   `yaml:"location"`
	Type        string   `yaml:"type"`
	Want        string   `yaml:"want"` // keep | drop
	Why         string   `yaml:"why"`
}

// readProfileYAML decodes profile/<name> into out, rejecting unknown keys.
// ok is false when the file does not exist.
func readProfileYAML(t *testing.T, name string, out any) (ok bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(profileDir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a typo like "title_dropp:" is an error
	if err := dec.Decode(out); err != nil {
		t.Fatalf("parse profile/%s: %v", name, err)
	}
	return true
}

func TestDecideGolden(t *testing.T) {
	var w testWords // its yaml tags are the layout of profile/prefilter.yaml
	var golden struct {
		Jobs []goldenJob `yaml:"jobs"`
	}
	if !readProfileYAML(t, "prefilter.yaml", &w) || !readProfileYAML(t, "prefilter-golden.yaml", &golden) {
		t.Skip("profile/prefilter.yaml or profile/prefilter-golden.yaml missing (private files)")
	}
	// The program reads the same file into PrefilterConfig: its yaml tags
	// must accept every key of the real file too.
	var cfg PrefilterConfig
	readProfileYAML(t, "prefilter.yaml", &cfg)
	if cfg.IsEmpty() {
		t.Fatal("profile/prefilter.yaml: every word list is empty")
	}
	if len(golden.Jobs) == 0 {
		t.Fatal("profile/prefilter-golden.yaml has no jobs")
	}

	for i, g := range golden.Jobs {
		if g.Want != "keep" && g.Want != "drop" {
			t.Fatalf("job %d (%q): want is %q, must be keep or drop", i+1, g.Title, g.Want)
		}
		t.Run(fmt.Sprintf("%02d %s", i+1, g.Title), func(t *testing.T) {
			keep, reason := callDecide(decideCase{
				title: g.Title, departments: g.Departments, location: g.Location, employmentType: g.Type,
			}, w)
			if keep != (g.Want == "keep") {
				t.Errorf("title %q, departments %q, location %q, type %q: keep = %v (reason %q), want %s (%s)",
					g.Title, g.Departments, g.Location, g.Type, keep, reason, g.Want, g.Why)
			}
		})
	}
}
