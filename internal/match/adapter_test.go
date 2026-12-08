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

	"gogetjob/internal/source"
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

// callDetailStage runs your detail stage once on db.
//
//   - sources is keyed by companies.ats. For each entry, build a source.Source
//     whose Name and Fetch come from entry.fake.
//   - When entry.hasDetail is true, wrap the fake in a type of yours that
//     implements your DetailFetcher by calling entry.fake.detail(ctx, slug,
//     ref.SourceJobID, ref.URL); wrap its description in your Detail.
//     When it is false, pass a plain source.Source (no detail support).
//   - maxRequests is the cap of detail requests for this run; now is the
//     run's clock. If your stage takes a per-request timeout, pass
//     testDetailTimeout.
//   - Then call your stage and return its error.
func callDetailStage(ctx context.Context, db *sql.DB, sources map[string]testDetailSource, maxRequests int, now time.Time) error {
	cfg := DetailConfig{
		Sources:        map[string]source.Source{},
		MaxPerRun:      maxRequests,
		RequestTimeout: testDetailTimeout,
		// Only used when a detail brings a new employment type or places.
		EmploymentTypeDrop: words.EmploymentTypeDrop,
		Location:           toConfig(words).Location,
	}
	for ats, entry := range sources {
		if entry.hasDetail {
			cfg.Sources[ats] = fakeWithDetail{entry.fake}
		} else {
			cfg.Sources[ats] = entry.fake // Name and Fetch only
		}
	}
	return RunDetail(ctx, db, cfg, now)
}

// fakeWithDetail adds FetchDetail to a fake, so it is a source.DetailFetcher.
// Name and Fetch come from the embedded fake.
type fakeWithDetail struct {
	*fakeDetailSource
}

func (f fakeWithDetail) FetchDetail(ctx context.Context, slug string, ref source.JobRef) (source.Detail, error) {
	description, err := f.detail(ctx, slug, ref.SourceJobID, ref.URL)
	if err != nil {
		return source.Detail{}, err
	}
	fields := f.fieldsOf(ref.SourceJobID)
	return source.Detail{
		Description:    description,
		Location:       fields.location,
		Offices:        fields.offices,
		PostedAt:       fields.postedAt,
		EmploymentType: fields.employmentType,
	}, nil
}
