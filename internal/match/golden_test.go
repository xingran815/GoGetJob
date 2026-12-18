package match

// The golden set (issue #70): real jobs, one row per job with the result it
// must get at every stage. It checks the REAL word lists, prompt and score
// formula, not just the mechanics. Everything is in the git-ignored
// profile/ folder, so these tests are skipped where it is missing (CI, a
// fresh clone). How to run them and add a job: docs/golden-set.md.
//
//	profile/prefilter.yaml             the word lists
//	profile/golden/golden.yaml         the rows: facts and expected results
//	profile/golden/jobs/<id>.txt       the job text
//	profile/golden/answers/<id>.json   the model's answer of the last paid run
//
// A failure means: fix a word list, the prompt or the formula, or fix a
// label. Never the test.
//
// This file: the rows, the word filter and the queue order. The score and
// the alert: golden_score_test.go. The message: golden_message_test.go.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.yaml.in/yaml/v3"
)

// profileDir is the repo's profile/ folder, seen from this package.
var profileDir = filepath.Join("..", "..", "profile")

// goldenSet is profile/golden/golden.yaml.
type goldenSet struct {
	AlertLine float64      `yaml:"alert_line"` // the notify.min_overall the labels were made for
	TopLine   float64      `yaml:"top_line"`   // the lowest overall of a top fit
	Jobs      []goldenJob  `yaml:"jobs"`
	Order     []goldenPair `yaml:"order"`
}

// goldenJob is one row. A row with an id has a job text and goes through
// all stages. A row without one is a title only: it is checked by the word
// filter and the queue order, as far as it is labelled.
type goldenJob struct {
	ID             int64             `yaml:"id"` // jobs.id on the VM; 0 = a title only
	Company        string            `yaml:"company"`
	Title          string            `yaml:"title"`
	Location       string            `yaml:"location"`
	EmploymentType string            `yaml:"type"`
	Departments    []string          `yaml:"departments"`
	IsHidden       bool              `yaml:"hidden"` // the company hid it from its public board
	URL            string            `yaml:"url"`
	Want           goldenWant        `yaml:"want"`
	Why            string            `yaml:"why"`          // one line: the fact that decides
	KnownMiss      map[string]string `yaml:"known_miss"`   // stage → why the tool gets it wrong today; not a failure
	CorrectedOn    string            `yaml:"corrected_on"` // the owner set this label: ask before changing it
}

// goldenWant is the expected result at each stage. A stage the job must not
// reach is left out.
type goldenWant struct {
	Filter string    `yaml:"filter"` // keep | drop
	Queue  string    `yaml:"queue"`  // ranked (rank 1 or more) | zero
	Check  string    `yaml:"check"`  // pass | drop: the relevance check (#69), not tested yet
	Score  []float64 `yaml:"score"`  // [lowest, highest] overall
	Alert  string    `yaml:"alert"`  // yes | no
}

// goldenPair says that one job must rank higher than another.
type goldenPair struct {
	Higher goldenJob `yaml:"higher"`
	Lower  goldenJob `yaml:"lower"`
	Why    string    `yaml:"why"`
}

// Stages of a row, as in goldenMiss and as the keys of known_miss.
const (
	stageFilter = "filter"
	stageQueue  = "queue"
	stageScore  = "score"
	stageAlert  = "alert"
)

// goldenMiss is one expected result the tool did not reach.
type goldenMiss struct {
	job   goldenJob
	stage string // stageFilter, stageQueue, ...
	got   string
	want  string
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

// loadGoldenSet reads the rows and the word lists, or skips the test.
func loadGoldenSet(t *testing.T) (goldenSet, PrefilterConfig) {
	t.Helper()
	var set goldenSet
	var words PrefilterConfig
	if !readProfileYAML(t, "golden/golden.yaml", &set) || !readProfileYAML(t, "prefilter.yaml", &words) {
		t.Skip("profile/golden/golden.yaml or profile/prefilter.yaml missing (private files)")
	}
	if len(set.Jobs) == 0 || words.IsEmpty() || len(words.Boost) == 0 {
		t.Fatal("profile/golden/golden.yaml has no jobs, or profile/prefilter.yaml has no words or no boost list")
	}
	return set, words
}

// findFilterMisses runs the word filter on every row with a filter label.
func findFilterMisses(set goldenSet, words PrefilterConfig) []goldenMiss {
	var misses []goldenMiss
	for _, job := range set.Jobs {
		if job.Want.Filter == "" {
			continue
		}
		result, reason := decide(PrefilterJob{
			Title: job.Title, Departments: job.Departments, Location: job.Location, EmploymentType: job.EmploymentType,
		}, words)
		got := "keep"
		if result == decisionDrop {
			got = "drop"
		}
		if got != job.Want.Filter {
			misses = append(misses, goldenMiss{job, stageFilter, got + " " + reason, job.Want.Filter})
		}
	}
	return misses
}

// findQueueMisses ranks every row with a queue label.
func findQueueMisses(set goldenSet, boostWords []string) []goldenMiss {
	var misses []goldenMiss
	for _, job := range set.Jobs {
		if job.Want.Queue == "" {
			continue
		}
		rank := rankJob(job.Title, job.Departments, boostWords)
		if (rank > 0) != (job.Want.Queue == "ranked") {
			misses = append(misses, goldenMiss{job, stageQueue, fmt.Sprintf("rank %d", rank), job.Want.Queue})
		}
	}
	return misses
}

// withoutKnownMisses returns the misses that no row names in known_miss.
func withoutKnownMisses(misses []goldenMiss) []goldenMiss {
	return slices.DeleteFunc(slices.Clone(misses), func(miss goldenMiss) bool {
		return miss.job.KnownMiss[miss.stage] != ""
	})
}

// wantNoMisses fails the test for every miss that is not a known one, and
// for every known miss of these stages that the tool gets right by now: its
// known_miss line must go, or the next mistake there stays unseen.
func wantNoMisses(t *testing.T, set goldenSet, misses []goldenMiss, stages ...string) {
	t.Helper()
	for _, miss := range withoutKnownMisses(misses) {
		corrected := ""
		if miss.job.CorrectedOn != "" {
			corrected = " [the owner set this label on " + miss.job.CorrectedOn + ": ask before changing it]"
		}
		t.Errorf("%s: %s: got %s, want %s (%s)%s", miss.job, miss.stage, miss.got, miss.want, miss.job.Why, corrected)
	}
	for _, job := range set.Jobs {
		for _, stage := range stages {
			isMissed := slices.ContainsFunc(misses, func(miss goldenMiss) bool {
				return miss.stage == stage && miss.job.String() == job.String()
			})
			if job.KnownMiss[stage] != "" && !isMissed {
				t.Errorf("%s: %s is right now: remove its known_miss line", job, stage)
			}
		}
	}
}

// String names the job in a test message: "job 123 "GPU Engineer" (Berlin)".
func (job goldenJob) String() string {
	if job.ID == 0 {
		return fmt.Sprintf("title %q (%s)", job.Title, job.Location)
	}
	return fmt.Sprintf("job %d %q (%s)", job.ID, job.Title, job.Location)
}

func TestGolden_WordFilter(t *testing.T) {
	set, words := loadGoldenSet(t)
	wantNoMisses(t, set, findFilterMisses(set, words), stageFilter)
}

func TestGolden_QueueOrder(t *testing.T) {
	set, words := loadGoldenSet(t)
	wantNoMisses(t, set, findQueueMisses(set, words.Boost), stageQueue)

	for _, pair := range set.Order {
		higher := rankJob(pair.Higher.Title, pair.Higher.Departments, words.Boost)
		lower := rankJob(pair.Lower.Title, pair.Lower.Departments, words.Boost)
		if higher <= lower {
			t.Errorf("rank %d for %q, rank %d for %q: want the first higher (%s)",
				higher, pair.Higher.Title, lower, pair.Lower.Title, pair.Why)
		}
	}
}

// TestGolden_CatchesAWrongFilterWord: the set is only worth something if it
// turns red. "support" looks like a fair word against help desk jobs, and
// also drops technical support engineers.
func TestGolden_CatchesAWrongFilterWord(t *testing.T) {
	set, words := loadGoldenSet(t)
	words.TitleDrop = append(words.TitleDrop, "support")
	if len(withoutKnownMisses(findFilterMisses(set, words))) == 0 {
		t.Error(`no row failed with "support" on title_drop`)
	}
}

// minJobsPerKind is how many rows with a text each kind needs (#70).
const minJobsPerKind = 5

// TestGolden_SetIsComplete checks the rows themselves: each label is a
// known word, no stage is missing, score and alert agree, every kind has
// enough jobs, and one job is there in two cities (#68).
func TestGolden_SetIsComplete(t *testing.T) {
	set, _ := loadGoldenSet(t)
	countByKind := map[string]int{}
	countByName := map[string]int{} // company and title
	for _, job := range set.Jobs {
		if err := checkGoldenRow(job, set.AlertLine); err != nil {
			t.Errorf("%s: %v", job, err)
		}
		if job.ID != 0 {
			countByKind[goldenKind(job, set)]++
			countByName[job.Company+" "+job.Title]++
		}
	}

	t.Logf("jobs per kind: %v", countByKind)
	for _, kind := range []string{"dropped by a word", "dropped by the check", "capped", "below the alert line", "above the alert line", "top fit"} {
		if countByKind[kind] < minJobsPerKind {
			t.Errorf("%d jobs of kind %q, want at least %d", countByKind[kind], kind, minJobsPerKind)
		}
	}
	isInTwoCities := false
	for _, count := range countByName {
		isInTwoCities = isInTwoCities || count > 1
	}
	if !isInTwoCities {
		t.Error("no job is there in two cities: the same company and title twice")
	}
}

// goldenKind names what must happen to a job.
func goldenKind(job goldenJob, set goldenSet) string {
	want := job.Want
	switch {
	case want.Filter == "drop":
		return "dropped by a word"
	case want.Check == "drop":
		return "dropped by the check"
	case len(want.Score) != 2:
		return "unknown" // checkGoldenRow says why
	case want.Score[1] <= ruledOutMaxOverall:
		return "capped"
	case want.Alert == "no":
		return "below the alert line"
	case want.Score[0] >= set.TopLine:
		return "top fit"
	default:
		return "above the alert line"
	}
}

// checkGoldenRow returns what is wrong with a row, or nil.
func checkGoldenRow(job goldenJob, alertLine float64) error {
	want := job.Want
	labels := []struct {
		name, value string
		allowed     []string
	}{
		{"filter", want.Filter, []string{"", "keep", "drop"}},
		{"queue", want.Queue, []string{"", "ranked", "zero"}},
		{"check", want.Check, []string{"", "pass", "drop"}},
		{"alert", want.Alert, []string{"", "yes", "no"}},
	}
	for _, label := range labels {
		if !slices.Contains(label.allowed, label.value) {
			return fmt.Errorf("%s is %q, must be one of %q", label.name, label.value, label.allowed)
		}
	}
	for stage := range job.KnownMiss {
		if !slices.Contains([]string{stageFilter, stageQueue, stageScore, stageAlert}, stage) {
			return fmt.Errorf("known_miss names %q, which is no stage", stage)
		}
	}

	isScored := want.Check == "pass"
	switch {
	case job.Why == "":
		return errors.New("no why")
	case job.ID == 0 && want.Filter == "" && want.Queue == "":
		return errors.New("a title needs a filter or a queue label")
	case job.ID == 0:
		return nil
	case want.Filter == "", want.Filter == "keep" && (want.Queue == "" || want.Check == ""):
		return errors.New("a job with an id needs filter, and when kept queue and check")
	case !isScored && (want.Score != nil || want.Alert != ""):
		return errors.New("score and alert are only for a job with check: pass")
	case !isScored:
		return nil
	case len(want.Score) != 2 || want.Score[0] >= want.Score[1]:
		return fmt.Errorf("score is %v, must be [lowest, highest]", want.Score)
	case want.Alert == "yes" && want.Score[0] < alertLine, want.Alert != "yes" && want.Score[1] >= alertLine:
		return fmt.Errorf("score %v and alert %q do not agree: the alert line is %.1f", want.Score, want.Alert, alertLine)
	}
	return nil
}
