package match

// The fake scorer for the scoring stage tests (issue #28, part A). It plays
// the LLM: no network, no API key. It knows nothing about your types: the
// adapter (callScoreStage in adapter_test.go) turns its job and its answer
// into yours.
//
// What a test can script per job, by the job's number n (see scoreTitleOf):
//
//	answerWith(n, result)             a result in the plan's schema, default token counts
//	answerWithTokens(n, result, …)    the same, with its own token counts
//	answerWithText(n, text)           any answer text, e.g. one that does not parse
//	failWith(n, err)                  an error for this job only
//	failSystemic(n)                   a systemic error (errFakeSystemic)
//	waitForDeadline(n)                the call hangs until its context ends
//
// A job without a script gets goodScoreResult with the default token counts.
// The fake is safe for concurrent use. The tests at the end of this file
// check the fake itself; they pass before the stage exists.
//
// All data here is made up.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// What goes in and what comes out
// ---------------------------------------------------------------------------

// testScoreJob is what one call gives the scorer: everything the model
// reads about one job.
type testScoreJob struct {
	Company        string // companies.name
	Title          string // jobs.title; the fake finds the job's script by it
	Location       string // jobs.location; "" = unknown (NULL)
	EmploymentType string // jobs.employment_type; "" = unknown (NULL)
	Hidden         bool   // the company hid the job from its public board (jobs.is_listed = 0)
	Text           string // jobs.description: the job text that every quote must come from
}

// testScoreAnswer is what the scorer returns when the call itself worked.
type testScoreAnswer struct {
	Text         string // the answer as the model sends it: JSON in the plan's schema, or broken on purpose
	InputTokens  int    // tokens the model read (token = the unit an LLM counts and bills text in)
	CachedTokens int    // tokens read from the prompt cache
	OutputTokens int    // tokens the model wrote
}

// errFakeSystemic is the fake's systemic error: an error every job would
// hit in the same way. The adapter turns it into yours.
var errFakeSystemic = errors.New("fake scorer: the API key is wrong (a made-up systemic error)")

// Token counts of an answer that sets none.
const (
	defaultInputTokens  = 3000
	defaultCachedTokens = 2500
	defaultOutputTokens = 1500
)

// waitForDeadlineLimit ends a call that waits for its deadline when the
// context never ends, so a stage that passes no deadline fails the test
// instead of hanging it.
const waitForDeadlineLimit = 5 * time.Second

// ---------------------------------------------------------------------------
// The answer, in the schema of docs/phase2-plan.html, section 8
// ---------------------------------------------------------------------------

// testScoreResult is one answer of the model. The JSON keys are the ones
// of the plan's schema.
type testScoreResult struct {
	Categories      testCategories `json:"categories"`
	RedFlags        []testRedFlag  `json:"red_flags"`
	LocationVerdict string         `json:"location_verdict"` // "eligible", "unclear" or "not_eligible"
	EmploymentType  string         `json:"employment_type"`  // "full_time", "contract", "intern", "part_time" or "unknown"
	Salary          testSalary     `json:"salary"`
	Summary         string         `json:"summary"` // 1 or 2 lines for the alert
}

// testCategories are the four categories the model scores.
type testCategories struct {
	TechFit      testCategory `json:"tech_fit"`
	RoleFit      testCategory `json:"role_fit"`
	SeniorityFit testCategory `json:"seniority_fit"`
	LocationFit  testCategory `json:"location_fit"`
}

// testCategory is the model's answer for one category.
type testCategory struct {
	Score    int      `json:"score"`    // 0 to 10
	Evidence []string `json:"evidence"` // exact quotes from the job text
	Reason   string   `json:"reason"`
}

// testRedFlag is one warning sign the model found. No test sets one: #28
// does not say whether its evidence is checked like a category's.
type testRedFlag struct {
	Flag     string `json:"flag"`
	Evidence string `json:"evidence"`
}

// testSalary is what the job text says about pay.
type testSalary struct {
	Text   *string `json:"text"`   // nil = the job text names no salary
	Source string  `json:"source"` // "job_text" or "none"
}

// Location verdicts, as the model sends them.
const (
	verdictEligible    = "eligible"
	verdictUnclear     = "unclear"
	verdictNotEligible = "not_eligible"
)

// scoreJobText is the description of every test job that sets no other.
// The line break inside the second sentence is on purpose: see
// quoteAcrossLineBreak.
const scoreJobText = "We run large GPU clusters for AI training.\n" +
	"You tune the network fabric\nand the job scheduler.\n" +
	"5+ years in infrastructure engineering.\n" +
	"Based in our Example City office."

// Quotes for the tests. The first four are in scoreJobText letter for
// letter, each inside one line.
const (
	quoteTech      = "large GPU clusters for AI training"
	quoteRole      = "You tune the network fabric"
	quoteSeniority = "5+ years in infrastructure engineering"
	quoteLocation  = "Based in our Example City office"

	// In the job text, but with a line break where the quote has a space.
	quoteAcrossLineBreak = "the network fabric and the job scheduler"

	// Not in the job text: the model invented them.
	quoteInvented      = "own the reliability of our training clusters"
	quoteInventedOther = "10+ years of people management"
)

// goodScoreResult is an answer that passes every check for a job with
// scoreJobText. Its scores 10, 8, 6, 4 give overall 7.8 with the default
// weights (0.40×10 + 0.25×8 + 0.20×6 + 0.15×4).
func goodScoreResult() testScoreResult {
	return testScoreResult{
		Categories: testCategories{
			TechFit:      testCategory{Score: 10, Evidence: []string{quoteTech}, Reason: "GPU clusters are the core of the job."},
			RoleFit:      testCategory{Score: 8, Evidence: []string{quoteRole}, Reason: "Hands-on infrastructure role."},
			SeniorityFit: testCategory{Score: 6, Evidence: []string{quoteSeniority}, Reason: "Senior level."},
			LocationFit:  testCategory{Score: 4, Evidence: []string{quoteLocation}, Reason: "On site in one office."},
		},
		RedFlags:        []testRedFlag{}, // "[]" in JSON, not "null"
		LocationVerdict: verdictEligible,
		EmploymentType:  "full_time",
		Salary:          testSalary{Text: nil, Source: "none"},
		Summary:         "GPU cluster role in Example City.",
	}
}

// scoreResultWithScores is goodScoreResult with these four scores.
func scoreResultWithScores(tech, role, seniority, location int) testScoreResult {
	result := goodScoreResult()
	result.Categories.TechFit.Score = tech
	result.Categories.RoleFit.Score = role
	result.Categories.SeniorityFit.Score = seniority
	result.Categories.LocationFit.Score = location
	return result
}

// answerJSON writes a result as the JSON text the model would send.
func answerJSON(result testScoreResult) string {
	text, err := json.Marshal(result)
	if err != nil {
		panic(fmt.Sprintf("test setup: encode a score result: %v", err)) // cannot happen: only strings, ints and lists
	}
	return string(text)
}

// ---------------------------------------------------------------------------
// The fake scorer
// ---------------------------------------------------------------------------

// scoreTitleOf is the title of test job number n. Every test job has its
// own title, so the fake can find the job's script by it.
func scoreTitleOf(n int) string { return fmt.Sprintf("GPU Engineer %d", n) }

// scoreScript is what the fake does when it is called for one job. The
// first field that is set wins, in this order.
type scoreScript struct {
	waitsForDeadline bool            // hang until the call's context ends, then return its error
	err              error           // fail with this error
	answer           testScoreAnswer // answer with this
}

// scoreCall is one call the stage made to the fake.
type scoreCall struct {
	job           testScoreJob
	timeLeft      time.Duration // time left on the call's context when it started; 0 = no deadline
	afterSystemic bool          // the call started after the fake had returned a systemic error
}

// fakeScorer plays the LLM. Its score method is what the adapter calls.
type fakeScorer struct {
	mu               sync.Mutex
	scripts          map[string]scoreScript // title → what to do; no entry = a good answer
	calls            []scoreCall            // every call, in the order they started
	running          int                    // calls running right now
	mostRunning      int                    // the most calls that ran at the same time
	systemicReturned bool                   // a systemic error was returned

	// duringCall, when set, runs inside every call: after the call is
	// recorded, before it answers. Set it before the stage runs. When the
	// call's context has ended by the time it returns, the call fails with
	// the context's error.
	duringCall func(ctx context.Context, job testScoreJob)
}

func newFakeScorer() *fakeScorer {
	return &fakeScorer{scripts: map[string]scoreScript{}}
}

// score answers one call the way the job's script says. It records the
// call first.
func (f *fakeScorer) score(ctx context.Context, job testScoreJob) (testScoreAnswer, error) {
	f.mu.Lock()
	call := scoreCall{job: job, afterSystemic: f.systemicReturned}
	if deadline, ok := ctx.Deadline(); ok {
		call.timeLeft = time.Until(deadline)
	}
	f.calls = append(f.calls, call)
	f.running++
	f.mostRunning = max(f.mostRunning, f.running)
	script, hasScript := f.scripts[job.Title]
	duringCall := f.duringCall
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()

	if duringCall != nil {
		duringCall(ctx, job)
	}
	// Like a real client: once the call's context has ended, the answer is
	// the context's error, whatever the script says.
	if err := ctx.Err(); err != nil {
		return testScoreAnswer{}, err
	}
	switch {
	case script.waitsForDeadline:
		return testScoreAnswer{}, waitForEnd(ctx)
	case script.err != nil:
		if errors.Is(script.err, errFakeSystemic) {
			f.mu.Lock()
			f.systemicReturned = true
			f.mu.Unlock()
		}
		return testScoreAnswer{}, script.err
	case !hasScript:
		return answerWithDefaultTokens(answerJSON(goodScoreResult())), nil
	default:
		return script.answer, nil
	}
}

// waitForEnd blocks until ctx ends and returns its error, as an LLM client
// does when its deadline passes.
func waitForEnd(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(waitForDeadlineLimit):
		return fmt.Errorf("fake scorer: the call's context did not end within %v: does every call get its own deadline?", waitForDeadlineLimit)
	}
}

// answerWithDefaultTokens is an answer with this text and the default token counts.
func answerWithDefaultTokens(text string) testScoreAnswer {
	return testScoreAnswer{Text: text, InputTokens: defaultInputTokens, CachedTokens: defaultCachedTokens, OutputTokens: defaultOutputTokens}
}

// setScript stores what the fake does for job number n.
func (f *fakeScorer) setScript(n int, script scoreScript) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[scoreTitleOf(n)] = script
}

// answerWith makes calls for job n return result, with the default token counts.
func (f *fakeScorer) answerWith(n int, result testScoreResult) {
	f.setScript(n, scoreScript{answer: answerWithDefaultTokens(answerJSON(result))})
}

// answerWithTokens makes calls for job n return result with these token counts.
func (f *fakeScorer) answerWithTokens(n int, result testScoreResult, input, cached, output int) {
	f.setScript(n, scoreScript{answer: testScoreAnswer{
		Text: answerJSON(result), InputTokens: input, CachedTokens: cached, OutputTokens: output}})
}

// answerWithText makes calls for job n return text as it is, e.g. an
// answer that does not parse.
func (f *fakeScorer) answerWithText(n int, text string) {
	f.setScript(n, scoreScript{answer: answerWithDefaultTokens(text)})
}

// failWith makes calls for job n fail with err: an error for this job only.
func (f *fakeScorer) failWith(n int, err error) {
	f.setScript(n, scoreScript{err: err})
}

// failSystemic makes calls for job n fail with the systemic error.
func (f *fakeScorer) failSystemic(n int) {
	f.setScript(n, scoreScript{err: errFakeSystemic})
}

// waitForDeadline makes calls for job n hang until their context ends.
func (f *fakeScorer) waitForDeadline(n int) {
	f.setScript(n, scoreScript{waitsForDeadline: true})
}

// requests returns a copy of every call so far, in the order they started.
func (f *fakeScorer) requests() []scoreCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]scoreCall(nil), f.calls...)
}

// callCount returns how many calls were made so far.
func (f *fakeScorer) callCount() int { return len(f.requests()) }

// titlesCalled returns the title of every call so far, in the order they started.
func (f *fakeScorer) titlesCalled() []string {
	var titles []string
	for _, call := range f.requests() {
		titles = append(titles, call.job.Title)
	}
	return titles
}

// callsAfterSystemic returns how many calls started after the fake had
// returned a systemic error. The stage must keep this at 0.
func (f *fakeScorer) callsAfterSystemic() int {
	count := 0
	for _, call := range f.requests() {
		if call.afterSystemic {
			count++
		}
	}
	return count
}

// mostRunningAtOnce returns the most calls that ran at the same time.
func (f *fakeScorer) mostRunningAtOnce() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mostRunning
}

// waitUntilRunning blocks until at least count calls have run at the same
// time, or until limit has passed. Use it in duringCall to make calls
// overlap. It looks at the highest number so far, not at the number right
// now: the first call to leave must not make the others wait on.
func (f *fakeScorer) waitUntilRunning(count int, limit time.Duration) {
	giveUpAt := time.Now().Add(limit)
	for time.Now().Before(giveUpAt) {
		if f.mostRunningAtOnce() >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Tests of the fake itself
// ---------------------------------------------------------------------------

func TestFakeScorer_AnswersByScript(t *testing.T) {
	fake := newFakeScorer()
	jobError := errors.New("connection reset by test")
	fake.answerWithTokens(1, scoreResultWithScores(1, 2, 3, 4), 11, 22, 33)
	fake.answerWithText(2, "not JSON")
	fake.failWith(3, jobError)
	fake.failSystemic(4)
	ctx := context.Background()
	jobNumbered := func(n int) testScoreJob { return testScoreJob{Title: scoreTitleOf(n), Text: scoreJobText} }

	t.Run("a scripted result comes back as JSON with its token counts", func(t *testing.T) {
		answer, err := fake.score(ctx, jobNumbered(1))
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		var result testScoreResult
		if err := json.Unmarshal([]byte(answer.Text), &result); err != nil {
			t.Fatalf("the answer text is not JSON: %v\n%s", err, answer.Text)
		}
		if got := result.Categories; got.TechFit.Score != 1 || got.RoleFit.Score != 2 || got.SeniorityFit.Score != 3 || got.LocationFit.Score != 4 {
			t.Errorf("scores = %d, %d, %d, %d, want 1, 2, 3, 4",
				got.TechFit.Score, got.RoleFit.Score, got.SeniorityFit.Score, got.LocationFit.Score)
		}
		if answer.InputTokens != 11 || answer.CachedTokens != 22 || answer.OutputTokens != 33 {
			t.Errorf("tokens = %d, %d, %d, want 11, 22, 33", answer.InputTokens, answer.CachedTokens, answer.OutputTokens)
		}
	})

	t.Run("a scripted text comes back as it is", func(t *testing.T) {
		if answer, err := fake.score(ctx, jobNumbered(2)); err != nil || answer.Text != "not JSON" {
			t.Errorf("answer text = %q, err = %v, want %q and nil", answer.Text, err, "not JSON")
		}
	})

	t.Run("an error for one job comes back as it is", func(t *testing.T) {
		if _, err := fake.score(ctx, jobNumbered(3)); !errors.Is(err, jobError) || errors.Is(err, errFakeSystemic) {
			t.Errorf("err = %v, want the job's own error", err)
		}
		if n := fake.callsAfterSystemic(); n != 0 {
			t.Errorf("%d calls after a systemic error, want 0: none was returned yet", n)
		}
	})

	t.Run("a systemic error is errFakeSystemic, and later calls are marked", func(t *testing.T) {
		if _, err := fake.score(ctx, jobNumbered(4)); !errors.Is(err, errFakeSystemic) {
			t.Errorf("err = %v, want errFakeSystemic", err)
		}
		if _, err := fake.score(ctx, jobNumbered(5)); err != nil {
			t.Errorf("job without a script: err = %v, want a good answer", err)
		}
		if n := fake.callsAfterSystemic(); n != 1 {
			t.Errorf("%d calls after the systemic error, want 1", n)
		}
	})

	t.Run("every call is recorded, in order", func(t *testing.T) {
		want := []string{scoreTitleOf(1), scoreTitleOf(2), scoreTitleOf(3), scoreTitleOf(4), scoreTitleOf(5)}
		if got := fake.titlesCalled(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("calls for %q, want %q", got, want)
		}
	})
}

func TestFakeScorer_DefaultAnswerPassesTheQuoteCheck(t *testing.T) {
	answer, err := newFakeScorer().score(context.Background(), testScoreJob{Title: scoreTitleOf(1), Text: scoreJobText})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if answer.Text != answerJSON(goodScoreResult()) {
		t.Errorf("the default answer is not goodScoreResult:\n%s", answer.Text)
	}
	if answer.InputTokens != defaultInputTokens || answer.CachedTokens != defaultCachedTokens || answer.OutputTokens != defaultOutputTokens {
		t.Errorf("tokens = %d, %d, %d, want the defaults", answer.InputTokens, answer.CachedTokens, answer.OutputTokens)
	}
}

// Run with -race: several goroutines call the fake at the same time.
func TestFakeScorer_SafeForConcurrentUse(t *testing.T) {
	const callers = 4
	fake := newFakeScorer()
	fake.duringCall = func(context.Context, testScoreJob) {
		fake.waitUntilRunning(callers, 2*time.Second) // hold every call until all are in
	}

	var wg sync.WaitGroup
	for n := 1; n <= callers; n++ {
		wg.Go(func() {
			if _, err := fake.score(context.Background(), testScoreJob{Title: scoreTitleOf(n)}); err != nil {
				t.Errorf("call %d: %v", n, err)
			}
		})
	}
	wg.Wait()

	if got := fake.callCount(); got != callers {
		t.Errorf("%d calls recorded, want %d", got, callers)
	}
	if got := fake.mostRunningAtOnce(); got != callers {
		t.Errorf("most calls running at the same time = %d, want %d", got, callers)
	}
}

func TestFakeScorer_WaitForDeadline(t *testing.T) {
	fake := newFakeScorer()
	fake.waitForDeadline(1)
	const timeout = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	_, err := fake.score(ctx, testScoreJob{Title: scoreTitleOf(1)})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
	if left := fake.requests()[0].timeLeft; left <= 0 || left > timeout {
		t.Errorf("time left recorded = %v, want between 0 and %v", left, timeout)
	}
}
