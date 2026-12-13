package match

// TestRankGolden checks the REAL boost words (#40) against real job titles
// with labels, like TestDecideGolden does for the pre-filter. Both files
// live in the git-ignored profile/ folder, so the test is skipped where
// they are missing (CI, a fresh clone, a worktree).
//
//   profile/prefilter.yaml    the word lists; its boost list is checked here
//   profile/rank-golden.yaml  real jobs: which are ranked, which rank higher
//
// A failure means: fix the boost list, or fix a label. Never the test.

import (
	"fmt"
	"testing"
)

// rankGoldenJob is one job in profile/rank-golden.yaml.
type rankGoldenJob struct {
	Title       string   `yaml:"title"`
	Departments []string `yaml:"departments"` // optional
	Want        string   `yaml:"want"`        // ranked (rank 1 or more) | zero; only under jobs
	Why         string   `yaml:"why"`         // only under jobs
}

// rankGoldenPair says that one job must rank higher than another.
type rankGoldenPair struct {
	Higher rankGoldenJob `yaml:"higher"`
	Lower  rankGoldenJob `yaml:"lower"`
	Why    string        `yaml:"why"`
}

func TestRankGolden(t *testing.T) {
	var words testWords
	var golden struct {
		Jobs  []rankGoldenJob  `yaml:"jobs"`
		Order []rankGoldenPair `yaml:"order"`
	}
	if !readProfileYAML(t, "prefilter.yaml", &words) || !readProfileYAML(t, "rank-golden.yaml", &golden) {
		t.Skip("profile/prefilter.yaml or profile/rank-golden.yaml missing (private files)")
	}
	if len(words.Boost) == 0 {
		t.Skip("profile/prefilter.yaml has no boost list yet")
	}
	if len(golden.Jobs) == 0 {
		t.Fatal("profile/rank-golden.yaml has no jobs")
	}

	for i, g := range golden.Jobs {
		if g.Want != "ranked" && g.Want != "zero" {
			t.Fatalf("job %d (%q): want is %q, must be ranked or zero", i+1, g.Title, g.Want)
		}
		t.Run(fmt.Sprintf("%02d %s", i+1, g.Title), func(t *testing.T) {
			rank := rankJob(g.Title, g.Departments, words.Boost)
			if (rank > 0) != (g.Want == "ranked") {
				t.Errorf("title %q, departments %q: rank = %d, want %s (%s)", g.Title, g.Departments, rank, g.Want, g.Why)
			}
		})
	}
	for i, pair := range golden.Order {
		t.Run(fmt.Sprintf("order %02d %s", i+1, pair.Higher.Title), func(t *testing.T) {
			higher := rankJob(pair.Higher.Title, pair.Higher.Departments, words.Boost)
			lower := rankJob(pair.Lower.Title, pair.Lower.Departments, words.Boost)
			if higher <= lower {
				t.Errorf("rank %d for %q, rank %d for %q: want the first higher (%s)",
					higher, pair.Higher.Title, lower, pair.Lower.Title, pair.Why)
			}
		})
	}
}
