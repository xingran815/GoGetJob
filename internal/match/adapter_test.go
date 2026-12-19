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
	"errors"
	"fmt"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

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
	Boost              []string          `yaml:"boost"` // not a pre-filter list: the scoring order (#40)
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

// ---------------------------------------------------------------------------
// The scoring stage (issue #28, part A)
// ---------------------------------------------------------------------------

// testScoreConfig is the config of one scoring run, as the tests set it.
// The fields are the keys of config.yaml named in #28.
type testScoreConfig struct {
	MaxPerRun      int              // score.max_per_run: the most scoring calls in one run; 0 = none
	MaxPerDay      int              // score.max_per_day: the most scores rows made in one day
	RequestTimeout time.Duration    // score.request_timeout: the deadline of one call
	Workers        int              // score.workers: the most calls running at the same time
	Weights        testScoreWeights // score.weights
	KeepCallsDays  int              // score.keep_calls_days: score_calls rows older than this are deleted; 0 = keep forever (#58)
}

// testScoreWeights says how much each category counts in overall.
// In every test the four weights add up to 1.
type testScoreWeights struct {
	TechFit      float64 // weight of tech_fit, e.g. 0.40
	RoleFit      float64 // weight of role_fit
	SeniorityFit float64 // weight of seniority_fit
	LocationFit  float64 // weight of location_fit
}

// The tests want these two values in scores.model and scores.prompt_version.
const (
	testScoreModel         = "fake-model"
	testScorePromptVersion = "score-test-00000000"
)

// The call facts the adapter gives every call of the fake (#58): they go
// into score_calls and score_prompts.
const (
	testScoreSystemPrompt = "Made-up scoring instructions and profile."
	testScoreEffort       = "low"
	testScoreMaxTokens    = 16000
	testScoreMessageID    = "msg_fake_made_up"
	testScoreRequestID    = "req_fake_made_up"
	testScoreStopReason   = "end_turn"
)

// errScoreStageNotConnected is what callScoreStage returns until you
// connect it. Keep it afterwards: runScoreStageMayFail asks for it.
var errScoreStageNotConnected = errors.New("not implemented: connect callScoreStage in adapter_test.go")

// callScoreStage runs your scoring stage once on db.
//
//   - scorer: wrap the fake in a type of yours that implements your scorer
//     interface. Its method builds a testScoreJob from your job (company,
//     title, location, employment type, hidden flag, job text), calls
//     scorer.score with the ctx your stage gave it, and turns the
//     testScoreAnswer into your result and your three token counts.
//   - answer.Text is the answer as the model sends it: JSON in the schema
//     of docs/phase2-plan.html, section 8. Some tests break it on purpose.
//     If your stage decodes the text, pass it on as it is. If your scorer
//     decodes it, decode it in the wrapper with your own decode function,
//     and return a decode error as an error for this job.
//   - An error from scorer.score that is errFakeSystemic (ask errors.Is) is
//     the systemic one: return your systemic error. Return any other error
//     as it is: it is an error for this job only.
//   - scorer == nil means "no scorer". Pass your stage a plain nil then,
//     not a wrapper around the nil fake: an interface that holds a nil
//     pointer is not == nil.
//   - scores.model and scores.prompt_version must come out as
//     testScoreModel and testScorePromptVersion. Bring them to your stage
//     the way your design does: in the result, from a second method of the
//     scorer, or in the config.
//   - cfg: copy the five fields into your config.
//   - now is the run's clock: it says what "today" is for the cap per day,
//     and it is written to state_changed_at and scores.created_at (UTC
//     RFC 3339).
//   - Then call your stage and return its error.
func callScoreStage(ctx context.Context, db *sql.DB, scorer *fakeScorer, cfg testScoreConfig, now time.Time) error {
	stageCfg := ScoreConfig{
		MaxPerRun:      cfg.MaxPerRun,
		MaxPerDay:      cfg.MaxPerDay,
		RequestTimeout: cfg.RequestTimeout,
		Workers:        cfg.Workers,
		KeepCallsDays:  cfg.KeepCallsDays,
		Weights: ScoreWeights{
			TechFit:      cfg.Weights.TechFit,
			RoleFit:      cfg.Weights.RoleFit,
			SeniorityFit: cfg.Weights.SeniorityFit,
			LocationFit:  cfg.Weights.LocationFit,
		},
	}
	if scorer != nil { // else Scorer stays a plain nil
		stageCfg.Scorer = fakeScorerAdapter{scorer}
	}
	return RunScore(ctx, db, stageCfg, now)
}

// fakeScorerAdapter makes the fake a Scorer.
type fakeScorerAdapter struct {
	fake *fakeScorer
}

// Score passes the job to the fake and turns its answer into a ScoreAnswer.
// The answer text goes on as it is: the stage decodes it. Like the real
// scorer, it returns what it knows about the call also with an error: the
// request's facts, but no answer.
func (a fakeScorerAdapter) Score(ctx context.Context, job JobToScore) (ScoreAnswer, error) {
	answer := ScoreAnswer{
		PromptVersion: testScorePromptVersion,
		Facts: ScoreCallFacts{
			SystemPrompt:   testScoreSystemPrompt,
			UserMessage:    formatJobMessage(job),
			RequestedModel: testScoreModel,
			Effort:         testScoreEffort,
			MaxTokens:      testScoreMaxTokens,
		},
	}
	// testScoreJob has the same fields as JobToScore, so Go converts it directly.
	fakeAnswer, err := a.fake.score(ctx, testScoreJob(job))
	if errors.Is(err, errFakeSystemic) {
		return answer, fmt.Errorf("%w: %w", ErrScoreSystemic, err)
	}
	if err != nil {
		return answer, err
	}
	answer.Text = fakeAnswer.Text
	answer.Model = testScoreModel
	answer.InputTokens = int64(fakeAnswer.InputTokens)
	answer.CachedTokens = int64(fakeAnswer.CachedTokens)
	answer.OutputTokens = int64(fakeAnswer.OutputTokens)
	answer.Facts.StopReason = testScoreStopReason
	answer.Facts.MessageID = testScoreMessageID
	answer.Facts.RequestID = testScoreRequestID
	return answer, nil
}

// ---------------------------------------------------------------------------
// The notify stage (issue #41)
// ---------------------------------------------------------------------------

// testNotifyConfig is the config of one notify run, as the tests set it.
// The fields are the notify.* keys of config.yaml named in #41.
type testNotifyConfig struct {
	MinOverall float64 // notify.min_overall: the lowest overall that gets an alert
	TopOverall float64 // notify.top_overall: the lowest overall of a top fit
	MaxPerRun  int     // notify.max_per_run: the most sends in one run, failed ones included
	BaseURL    string  // notify.base_url: the web UI; a job's page is BaseURL + "/jobs/<id>"
}

// callNotifyStage runs RunNotify once on db, with the fake as its Sender.
// sender == nil means "no sender": the stage then gets a plain nil, not a
// wrapper around the nil fake (an interface that holds a nil pointer is
// not == nil). now is the run's clock, written to state_changed_at.
func callNotifyStage(ctx context.Context, db *sql.DB, sender *fakeSender, cfg testNotifyConfig, now time.Time) error {
	stageCfg := NotifyConfig{
		MinOverall: cfg.MinOverall,
		TopOverall: cfg.TopOverall,
		MaxPerRun:  cfg.MaxPerRun,
		BaseURL:    cfg.BaseURL,
	}
	if sender != nil { // else Sender stays a plain nil
		stageCfg.Sender = fakeSenderAdapter{sender}
	}
	return RunNotify(ctx, db, stageCfg, now)
}

// fakeSenderAdapter makes the fake a Sender.
type fakeSenderAdapter struct {
	fake *fakeSender
}

// Send turns the alert into a testAlert and passes it to the fake. The
// fake's systemic error becomes ErrNotifySystemic, its unclear refusal
// ErrNotifyUnclear; both errors stay in the chain.
// The facts are the fake's (fakeSendFacts), with or without an error.
func (a fakeSenderAdapter) Send(ctx context.Context, alert Alert) (AlertSendFacts, error) {
	err := a.fake.send(ctx, testAlert{
		JobID:          alert.JobID,
		Company:        alert.Company,
		Title:          alert.Title,
		Location:       alert.Location,
		OtherLocations: alert.OtherLocations,
		EmploymentType: alert.EmploymentType,
		Hidden:         alert.Hidden,
		Overall:        alert.Overall,
		IsTopFit:       alert.IsTopFit,
		// AlertScores has the same fields as testCategoryScores, so Go converts it directly.
		Scores:     testCategoryScores(alert.Scores),
		Fits:       alert.Fits,
		Gap:        alert.Gap,
		Summary:    alert.Summary,
		PostingURL: alert.PostingURL,
		JobPageURL: alert.JobPageURL,
	})
	facts := fakeSendFacts(alert.JobID, alert.IsTopFit, err)
	if errors.Is(err, errFakeSendSystemic) {
		return facts, fmt.Errorf("%w: %w", ErrNotifySystemic, err)
	}
	if errors.Is(err, errFakeSendUnclear) {
		return facts, fmt.Errorf("%w: %w", ErrNotifyUnclear, err)
	}
	return facts, err
}

// ---------------------------------------------------------------------------
// The real scorer (issue #39)
// ---------------------------------------------------------------------------

// testRealScorerConfig is what a test sets on the real scorer: the two
// score.* keys of config.yaml and the text of the profile file.
type testRealScorerConfig struct {
	Model   string // score.model, e.g. "claude-opus-5-5"
	Effort  string // score.effort: low, medium, high, xhigh or max
	Profile string // the text of profile/score-profile.md
}

// newRealScorer builds the real scorer (the Anthropic client of score.go)
// with cfg, and returns it as a Scorer. The API key and the API's address
// come from the environment (ANTHROPIC_API_KEY, ANTHROPIC_BASE_URL): every
// test points both at a fake API before it calls this function.
func newRealScorer(cfg testRealScorerConfig) Scorer {
	effort := anthropic.OutputConfigEffort(cfg.Effort)
	return newAnthropicClient(newAnthropicConfig(0, cfg.Model, effort), cfg.Profile)
}
