package match

// The fake sender for the notify stage tests (issue #41). It plays
// Telegram: no network, no bot token. It knows nothing about your types:
// the adapter (callNotifyStage in adapter_test.go) turns your alert into a
// testAlert.
//
// What a test can script per job, by the job's ID:
//
//	failWith(id, err)   the send fails with an error for this job only
//	failSystemic(id)    the send fails with the systemic error (errFakeSendSystemic)
//	failUnclear(id)     the send fails, and it is unclear whether the job or the chat
//	                    is at fault (errFakeSendUnclear)
//	sendWorks(id)       the send works again (the cause was fixed)
//
// A job without a script is sent without an error. What a send gives back
// besides the error (text, status, message id) is fakeSendFacts. Like the real sender
// (#43), a send whose context has ended fails with an error for this job
// that wraps the context's error, whatever the script says; with
// answersBeforeCancel set, the answer came back first and the send works.
// The fake is safe for concurrent use. The test at the end of this file checks the fake itself,
// so that the stage tests can trust what it records.
//
// All data here is made up.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// What goes in
// ---------------------------------------------------------------------------

// testAlert is what the sender is given about one job: everything the
// message shows (#41, Scope: "The alert carries what the sender needs").
type testAlert struct {
	JobID          int64              // jobs.id
	Company        string             // companies.name
	Title          string             // jobs.title
	Location       string             // jobs.location; "" = unknown (NULL)
	OtherLocations []string           // the places of the other postings of the job (#68)
	EmploymentType string             // jobs.employment_type; "" = unknown (NULL)
	Hidden         bool               // the company hid the job from its public board (jobs.is_listed = 0)
	Overall        float64            // scores.overall of the job's newest scores row
	IsTopFit       bool               // overall reaches notify.top_overall
	Scores         testCategoryScores // the four category scores of that row
	Fits           string             // scores.fits of that row; "" = NULL (scored before #71) or nothing to say
	Gap            string             // scores.gap of that row; "" as for Fits
	Summary        string             // scores.reasoning of that row: 1 or 2 lines
	PostingURL     string             // jobs.url: the posting on the company's board
	JobPageURL     string             // notify.base_url + "/jobs/<id>": the job's page in the web UI (#42)
}

// testCategoryScores are the four scores (0 to 10) of one scores row,
// from scores.categories.
type testCategoryScores struct {
	TechFit      int
	RoleFit      int
	SeniorityFit int
	LocationFit  int
}

// errFakeSendSystemic is the fake's systemic error: an error every job
// would hit in the same way. The adapter turns it into yours.
var errFakeSendSystemic = errors.New("fake sender: the bot token is wrong (a made-up systemic error)")

// errFakeSendUnclear is the fake's unclear refusal: like an unknown 400
// from Telegram, the job's text or the chat may be at fault. The adapter
// turns it into ErrNotifyUnclear.
var errFakeSendUnclear = errors.New("fake sender: Bad Request: some new reason (a made-up unclear refusal)")

// ---------------------------------------------------------------------------
// The fake sender
// ---------------------------------------------------------------------------

// sendCall is one call the stage made to the fake.
type sendCall struct {
	alert         testAlert
	afterSystemic bool // the call started after the fake had returned a systemic error
}

// fakeSender plays Telegram. Its send method is what the adapter calls.
type fakeSender struct {
	mu               sync.Mutex
	errs             map[int64]error // job ID → the error its sends return; no entry = the send works
	calls            []sendCall      // every call, failed ones included, in the order they started
	systemicReturned bool            // a systemic error was returned

	// duringSend, when set, runs inside every call: after the call is
	// recorded, before it returns. Set it before the stage runs.
	duringSend func(ctx context.Context, alert testAlert)

	// answersBeforeCancel: Telegram's answer came back before the context
	// ended, so a send works even when ctx ends during duringSend.
	answersBeforeCancel bool
}

func newFakeSender() *fakeSender {
	return &fakeSender{errs: map[int64]error{}}
}

// send delivers one alert the way the job's script says. It records the
// call first.
func (f *fakeSender) send(ctx context.Context, alert testAlert) error {
	f.mu.Lock()
	f.calls = append(f.calls, sendCall{alert: alert, afterSystemic: f.systemicReturned})
	err := f.errs[alert.JobID]
	duringSend := f.duringSend
	answersBeforeCancel := f.answersBeforeCancel
	f.mu.Unlock()

	if duringSend != nil {
		duringSend(ctx, alert)
	}
	// Like the real sender: an ended context is an error for this job.
	if ctxErr := ctx.Err(); ctxErr != nil && !answersBeforeCancel {
		return fmt.Errorf("fake sender: job %d: %w", alert.JobID, ctxErr)
	}
	if errors.Is(err, errFakeSendSystemic) {
		f.mu.Lock()
		f.systemicReturned = true
		f.mu.Unlock()
	}
	return err
}

// failWith makes sends for job id fail with err: an error for this job only.
func (f *fakeSender) failWith(id int64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[id] = err
}

// failSystemic makes sends for job id fail with the systemic error.
func (f *fakeSender) failSystemic(id int64) {
	f.failWith(id, errFakeSendSystemic)
}

// failUnclear makes sends for job id fail with the unclear refusal.
func (f *fakeSender) failUnclear(id int64) {
	f.failWith(id, errFakeSendUnclear)
}

// sendWorks makes sends for job id work again.
func (f *fakeSender) sendWorks(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.errs, id)
}

// requests returns a copy of every call so far, in the order they started.
func (f *fakeSender) requests() []sendCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// callCount returns how many calls were made so far, failed ones included.
func (f *fakeSender) callCount() int { return len(f.requests()) }

// jobsCalled returns the job ID of every call so far, in the order they started.
func (f *fakeSender) jobsCalled() []int64 {
	var ids []int64
	for _, call := range f.requests() {
		ids = append(ids, call.alert.JobID)
	}
	return ids
}

// alertFor returns the alert of the last call for job id, and whether
// there was one.
func (f *fakeSender) alertFor(id int64) (testAlert, bool) {
	calls := f.requests()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].alert.JobID == id {
			return calls[i].alert, true
		}
	}
	return testAlert{}, false
}

// callsAfterSystemic returns how many calls started after the fake had
// returned a systemic error. The stage must keep this at 0.
func (f *fakeSender) callsAfterSystemic() int {
	count := 0
	for _, call := range f.requests() {
		if call.afterSystemic {
			count++
		}
	}
	return count
}

// fakeSendFacts are the facts a fake send gives back (#59), made from the
// job's id and the send's error, the way the real sender sets them:
//
//	worked             → status 200, message id fakeMessageID(jobID)
//	the context ended  → status 0: no answer came
//	systemic error     → status 401, like a wrong bot token
//	any other error    → status 400, like "message is too long" or an
//	                     unclear refusal
//
// In every case the text is fakeMessageText(jobID), the alert is silent
// unless it is a top fit, and it has the buttons fakeButtonsJSON.
func fakeSendFacts(jobID int64, isTopFit bool, err error) AlertSendFacts {
	facts := AlertSendFacts{MessageText: fakeMessageText(jobID), IsSilent: !isTopFit, ButtonsJSON: fakeButtonsJSON}
	switch {
	case err == nil:
		facts.HTTPStatus = 200
		facts.TelegramMessageID = fakeMessageID(jobID)
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		// no answer: status 0
	case errors.Is(err, errFakeSendSystemic):
		facts.HTTPStatus = 401
	default:
		facts.HTTPStatus = 400
	}
	return facts
}

// fakeButtonsJSON are the buttons of every fake alert.
const fakeButtonsJSON = `[[{"text":"Open posting","url":"https://jobs.example.com/1"}]]` // made up

// fakeMessageText is the text the fake "sends" for a job.
func fakeMessageText(jobID int64) string {
	return fmt.Sprintf("fake alert for job %d (made up)", jobID)
}

// fakeMessageID is the Telegram message id the fake gives a job's send that worked.
func fakeMessageID(jobID int64) int64 { return 5000 + jobID }

// ---------------------------------------------------------------------------
// Tests of the fake itself
// ---------------------------------------------------------------------------

func TestFakeSender_SendsByScript(t *testing.T) {
	fake := newFakeSender()
	jobError := errors.New("message too long (made up)")
	fake.failWith(2, jobError)
	fake.failSystemic(3)
	ctx := context.Background()
	alertFor := func(id int64) testAlert { return testAlert{JobID: id, Title: scoreTitleOf(int(id))} }

	t.Run("a job without a script is sent", func(t *testing.T) {
		if err := fake.send(ctx, alertFor(1)); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})

	t.Run("an error for one job comes back as it is", func(t *testing.T) {
		if err := fake.send(ctx, alertFor(2)); !errors.Is(err, jobError) || errors.Is(err, errFakeSendSystemic) {
			t.Errorf("err = %v, want the job's own error", err)
		}
		if n := fake.callsAfterSystemic(); n != 0 {
			t.Errorf("%d calls after a systemic error, want 0: none was returned yet", n)
		}
	})

	t.Run("a systemic error is errFakeSendSystemic, and later calls are marked", func(t *testing.T) {
		if err := fake.send(ctx, alertFor(3)); !errors.Is(err, errFakeSendSystemic) {
			t.Errorf("err = %v, want errFakeSendSystemic", err)
		}
		if err := fake.send(ctx, alertFor(4)); err != nil {
			t.Errorf("job without a script: err = %v, want nil", err)
		}
		if n := fake.callsAfterSystemic(); n != 1 {
			t.Errorf("%d calls after the systemic error, want 1", n)
		}
	})

	t.Run("sendWorks clears a script", func(t *testing.T) {
		fake.sendWorks(2)
		if err := fake.send(ctx, alertFor(2)); err != nil {
			t.Errorf("err = %v, want nil after sendWorks", err)
		}
	})

	t.Run("a send whose context has ended fails with the context's error", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := fake.send(cancelled, alertFor(5)); !errors.Is(err, context.Canceled) || errors.Is(err, errFakeSendSystemic) {
			t.Errorf("err = %v, want one that wraps context.Canceled", err)
		}
	})

	t.Run("every call is recorded, in order, failed ones included", func(t *testing.T) {
		if got, want := fake.jobsCalled(), []int64{1, 2, 3, 4, 2, 5}; !slices.Equal(got, want) {
			t.Errorf("calls for jobs %v, want %v", got, want)
		}
		if alert, ok := fake.alertFor(3); !ok || alert.Title != scoreTitleOf(3) {
			t.Errorf("alertFor(3) = %+v, %v, want the alert of job 3", alert, ok)
		}
		if _, ok := fake.alertFor(9); ok {
			t.Error("alertFor(9) found an alert, want none: job 9 was never sent")
		}
	})
}
