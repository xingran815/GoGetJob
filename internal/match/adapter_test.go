package match

// The one file of tests you edit. The tests call these two functions,
// never your code directly, so the names and types of your decide function,
// its input and its config are yours to choose.
//
// Replace each body with a call to your code, converting the arguments to
// your types. Until then every test fails with "not implemented".

import (
	"context"
	"database/sql"
	"time"
)

// testWords are word lists for the tests. TestDecide and TestStage use
// neutral test data, so tuning the real lists never breaks them;
// TestDecideGolden fills it from the private profile/prefilter.yaml.
type testWords struct {
	EmploymentTypeDrop []string          `yaml:"employment_type_drop"` // e.g. "Temporary Mission"
	DepartmentDrop     []string          `yaml:"department_drop"`      // a match in a department name drops the job
	TitleDrop          []string          `yaml:"title_drop"`           // whole words or phrases; a match drops the job
	Location           testLocationWords `yaml:"location"`
}

// testLocationWords are the lists for one location part.
type testLocationWords struct {
	Keep             []string `yaml:"keep"`               // keeps the part
	Drop             []string `yaml:"drop"`               // drops the part, whatever else it names
	DropUnlessRemote []string `yaml:"drop_unless_remote"` // drops the part, unless it also says "remote"
	USCodesDrop      []string `yaml:"us_codes_drop"`      // US state codes: weaker than keep words
}

// toConfig copies the test word lists into the real config, field by field.
func toConfig(w testWords) PrefilterConfig {
	return PrefilterConfig{
		EmploymentTypeDrop: w.EmploymentTypeDrop,
		DepartmentDrop:     w.DepartmentDrop,
		TitleDrop:          w.TitleDrop,
		Location: LocationWords{
			Keep:             w.Location.Keep,
			Drop:             w.Location.Drop,
			DropUnlessRemote: w.Location.DropUnlessRemote,
			USCodesDrop:      w.Location.USCodesDrop,
		},
	}
}

// callDecide runs your decide function on one job with the word lists w.
func callDecide(c decideCase, w testWords) (keep bool, reason string) {
	job := PrefilterJob{
		Title:          c.title,
		Departments:    c.departments,
		Location:       c.location,
		EmploymentType: c.employmentType,
	}
	result, reason := decide(job, toConfig(w))
	return result == decisionKeep, reason
}

// callStage runs your pre-filter stage once on db, with the word lists w
// and now as the run's clock (written to state_changed_at, UTC RFC 3339).
func callStage(ctx context.Context, db *sql.DB, w testWords, now time.Time) error {
	return RunPrefilter(ctx, db, toConfig(w), now)
}
