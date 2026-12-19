package match

// Tests for issue #59: the record of every alert send, and the debug run.
//
// Rules these tests check:
//
//   - Every send the stage started leaves one alert_sends row, failed ones
//     included: the exact message text, the scores row the alert was built
//     from (the job's newest), Telegram's HTTP status (NULL when no answer
//     came), Telegram's message id (NULL when the send failed), the error,
//     is_systemic, the duration, sent_at = the run's clock.
//   - The row also says whether the alert was silent, which buttons it had
//     (NULL = none) and why Telegram refused them (NULL = it did not) (#71).
//   - is_systemic = 1 when no attempt was counted: a systemic error, or the
//     run was cancelled during the send. The job's attempts stay as they
//     were (the rules of notify_test.go).
//   - A run cancelled before a send starts makes no row for it.
//   - The row is written last: when it cannot be written, the job is still
//     saved as 'notified' (at least once) and the run stops with an error.
//   - No row and no log line holds the bot token or the chat id: the
//     Sender never hands them over (cmd/gogetjob/sender_test.go checks it
//     with the real Telegram sender; internal/telegram/sender_test.go
//     checks the sender's facts).
//   - The debug run (RunNotifyDebug, `gogetjob notify -job N`) builds the
//     alert from the job's newest scores row whatever its state, prints the
//     message text and the scores row id, sends nothing and writes nothing.
//     An unknown job, or a job without a scores row, is an error.
//
// The fake sender (notify_fake_test.go) plays Telegram; its facts are
// fakeSendFacts. All data here is made up. No network.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// storedSend is one alert_sends row.
type storedSend struct {
	JobID             int64
	SentAt            string
	ScoresID          int64
	MessageText       string
	HTTPStatus        sql.NullInt64
	TelegramMessageID sql.NullInt64
	Error             sql.NullString
	IsSystemic        bool
	DurationMS        int64
	IsSilent          bool
	Buttons           sql.NullString
	ButtonsRefused    sql.NullString
}

// getAlertSends returns the alert_sends rows of one job, oldest first.
func getAlertSends(t *testing.T, db *sql.DB, jobID int64) []storedSend {
	t.Helper()
	rows, err := db.Query(`
		SELECT job_id, sent_at, scores_id, message_text, http_status, telegram_message_id, error, is_systemic, duration_ms,
		       is_silent, buttons, buttons_refused
		FROM alert_sends
		WHERE job_id = ?
		ORDER BY id`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var sends []storedSend
	for rows.Next() {
		var s storedSend
		if err := rows.Scan(&s.JobID, &s.SentAt, &s.ScoresID, &s.MessageText, &s.HTTPStatus, &s.TelegramMessageID,
			&s.Error, &s.IsSystemic, &s.DurationMS, &s.IsSilent, &s.Buttons, &s.ButtonsRefused); err != nil {
			t.Fatal(err)
		}
		sends = append(sends, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return sends
}

// getOnlyAlertSend returns the one alert_sends row of a job, and stops the
// test when the job has none or more than one.
func getOnlyAlertSend(t *testing.T, db *sql.DB, jobID int64) storedSend {
	t.Helper()
	sends := getAlertSends(t, db, jobID)
	if len(sends) != 1 {
		t.Fatalf("job %d has %d alert_sends rows, want 1", jobID, len(sends))
	}
	return sends[0]
}

// getNewestScoresID returns the id of the job's newest scores row.
func getNewestScoresID(t *testing.T, db *sql.DB, jobID int64) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT MAX(id) FROM scores WHERE job_id = ?`, jobID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// nullInt is a non-NULL sql.NullInt64.
func nullInt(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }

// nullText is a non-NULL sql.NullString.
func nullText(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// runAt is the run's clock as the stage writes it.
func runAt(now time.Time) string { return now.UTC().Format(time.RFC3339) }

// ---------------------------------------------------------------------------
// 1. A send that works
// ---------------------------------------------------------------------------

// The job has two scores rows: the alert, and its row, use the newer one.
func TestAlertSends_SendThatWorksIsRecorded(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 5})
	addScoresRow(t, db, job, 7.8, testCategoryValues, "Newer summary.", scoreJobTime(2)) // made up
	sender := newFakeSender()
	const sendTime = 20 * time.Millisecond
	sender.duringSend = func(context.Context, testAlert) { time.Sleep(sendTime) }
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	got := getOnlyAlertSend(t, db, job)
	want := storedSend{
		JobID:             job,
		SentAt:            runAt(notifyNow),
		ScoresID:          getNewestScoresID(t, db, job),
		MessageText:       fakeMessageText(job),
		HTTPStatus:        nullInt(200),
		TelegramMessageID: nullInt(fakeMessageID(job)),
		DurationMS:        got.DurationMS, // checked below
		IsSilent:          true,           // 7.8 is not a top fit
		Buttons:           nullText(fakeButtonsJSON),
	}
	if got != want {
		t.Errorf("alert_sends row:\n got  %+v\n want %+v", got, want)
	}
	if got.DurationMS < sendTime.Milliseconds() {
		t.Errorf("duration_ms = %d, want at least %d: the send took that long", got.DurationMS, sendTime.Milliseconds())
	}
}

// factsSender gives every send the same facts; no send fails.
type factsSender struct{ facts AlertSendFacts }

func (s factsSender) Send(context.Context, Alert) (AlertSendFacts, error) { return s.facts, nil }

func TestAlertSends_SoundAndButtonsAreRecorded(t *testing.T) {
	const refusal = "Bad Request: BUTTON_URL_INVALID"
	tests := []struct {
		name  string
		facts AlertSendFacts
		want  storedSend // only the three columns of #71
	}{
		{"it rang, with buttons", AlertSendFacts{ButtonsJSON: fakeButtonsJSON}, storedSend{Buttons: nullText(fakeButtonsJSON)}},
		{"silent, no buttons", AlertSendFacts{IsSilent: true}, storedSend{IsSilent: true}},
		{"the buttons were refused", AlertSendFacts{ButtonsRefused: refusal}, storedSend{ButtonsRefused: nullText(refusal)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			job := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 8})
			logOutput := captureLog(t)

			err := RunNotify(context.Background(), db, NotifyConfig{Sender: factsSender{tt.facts}, MaxPerRun: 1}, notifyNow)

			if err != nil {
				t.Fatal(err)
			}
			got := getOnlyAlertSend(t, db, job)
			if got.IsSilent != tt.want.IsSilent || got.Buttons != tt.want.Buttons || got.ButtonsRefused != tt.want.ButtonsRefused {
				t.Errorf("is_silent %v, buttons %v, buttons_refused %v; want %v, %v, %v",
					got.IsSilent, got.Buttons, got.ButtonsRefused, tt.want.IsSilent, tt.want.Buttons, tt.want.ButtonsRefused)
			}
			if isLogged := strings.Contains(logOutput.String(), "buttons refused job=1"); isLogged != tt.want.ButtonsRefused.Valid {
				t.Errorf("refused buttons in the log = %v, want %v\nlog:\n%s", isLogged, tt.want.ButtonsRefused.Valid, logOutput)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. A send that fails for this alert
// ---------------------------------------------------------------------------

func TestAlertSends_FailedSendForThisAlertIsRecorded(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	sender := newFakeSender()
	sender.failWith(job, fmt.Errorf("rejected by Telegram (400: Bad Request: message is too long) (made up)"))
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	got := getOnlyAlertSend(t, db, job)
	if got.MessageText != fakeMessageText(job) || got.HTTPStatus != nullInt(400) || got.TelegramMessageID.Valid {
		t.Errorf("text %q, status %v, message id %v; want the text, 400, NULL", got.MessageText, got.HTTPStatus, got.TelegramMessageID)
	}
	if !got.Error.Valid || !strings.Contains(got.Error.String, "message is too long") || got.IsSystemic {
		t.Errorf("error %v, is_systemic %v; want the error text and 0", got.Error, got.IsSystemic)
	}
	if attempts := getScoreStateRow(t, db, job).Attempts; attempts != 1 {
		t.Errorf("attempts = %d, want 1, as before #59", attempts)
	}
}

// Each send has a row of its own: a failed send, then one that works in
// the next run, leave two rows, oldest first.
func TestAlertSends_EverySendKeepsItsOwnRow(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	sender := newFakeSender()
	sender.failWith(job, fmt.Errorf("message is too long (made up)"))
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)
	sender.sendWorks(job)
	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyLaterRun)

	sends := getAlertSends(t, db, job)
	if len(sends) != 2 {
		t.Fatalf("%d rows, want 2", len(sends))
	}
	if sends[0].SentAt != runAt(notifyNow) || !sends[0].Error.Valid {
		t.Errorf("first row: sent_at %s, error %v; want the first run and its error", sends[0].SentAt, sends[0].Error)
	}
	if sends[1].SentAt != runAt(notifyLaterRun) || sends[1].Error.Valid || sends[1].TelegramMessageID != nullInt(fakeMessageID(job)) {
		t.Errorf("second row: sent_at %s, error %v, message id %v; want the later run, no error, the message id",
			sends[1].SentAt, sends[1].Error, sends[1].TelegramMessageID)
	}
}

// ---------------------------------------------------------------------------
// 3. A systemic error
// ---------------------------------------------------------------------------

func TestAlertSends_SystemicErrorIsRecordedAndCountsNoAttempt(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	first := addScoredJob(t, db, company, 1, notifyJob{overall: 8, attempts: 1})
	second := addScoredJob(t, db, company, 2, notifyJob{overall: 9})
	sender := newFakeSender()
	sender.failSystemic(first)
	captureLog(t)

	runNotifyStageMayFail(t, context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

	got := getOnlyAlertSend(t, db, first)
	if !got.Error.Valid || !strings.Contains(got.Error.String, errFakeSendSystemic.Error()) || !got.IsSystemic {
		t.Errorf("error %v, is_systemic %v; want the error and 1", got.Error, got.IsSystemic)
	}
	if got.MessageText != fakeMessageText(first) || got.HTTPStatus != nullInt(401) {
		t.Errorf("text %q, status %v; want the text and 401", got.MessageText, got.HTTPStatus)
	}
	if attempts := getScoreStateRow(t, db, first).Attempts; attempts != 1 {
		t.Errorf("attempts = %d, want 1: unchanged by a systemic error", attempts)
	}
	if sends := getAlertSends(t, db, second); len(sends) != 0 {
		t.Errorf("job 2 has %d rows, want 0: no send starts after a systemic error", len(sends))
	}
}

// ---------------------------------------------------------------------------
// 4. A cancelled run
// ---------------------------------------------------------------------------

func TestAlertSends_RunCancelledBeforeASendMakesNoRow(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	sender := newFakeSender()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	captureLog(t)

	runNotifyStageMayFail(t, ctx, db, sender, defaultNotifyConfig(), notifyNow)

	if n := countRows(t, db, "alert_sends"); n != 0 {
		t.Errorf("%d alert_sends rows, want 0: no send started", n)
	}
}

// The cancel comes while the send of job 1 is out: that send started, so
// it has a row (is_systemic 1, no attempt counted); job 2's never started.
func TestAlertSends_SendCutOffByTheCancelIsRecorded(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	first := addScoredJob(t, db, company, 1, notifyJob{overall: 8})
	second := addScoredJob(t, db, company, 2, notifyJob{overall: 9})
	sender := newFakeSender()
	ctx, cancel := context.WithCancel(context.Background())
	sender.duringSend = func(context.Context, testAlert) { cancel() }
	captureLog(t)

	runNotifyStageMayFail(t, ctx, db, sender, defaultNotifyConfig(), notifyNow)

	got := getOnlyAlertSend(t, db, first)
	if !got.Error.Valid || !got.IsSystemic || got.HTTPStatus.Valid {
		t.Errorf("error %v, is_systemic %v, status %v; want the cancel's error, 1, NULL", got.Error, got.IsSystemic, got.HTTPStatus)
	}
	if attempts := getScoreStateRow(t, db, first).Attempts; attempts != 0 {
		t.Errorf("attempts = %d, want 0", attempts)
	}
	if sends := getAlertSends(t, db, second); len(sends) != 0 {
		t.Errorf("job 2 has %d rows, want 0", len(sends))
	}
}

// The cancel comes during the send, but Telegram's answer came back first:
// the alert is out, so its row is a send that worked, also in a cancelled run.
func TestAlertSends_SendThatWorkedBeforeACancelIsRecorded(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 8})
	sender := newFakeSender()
	sender.answersBeforeCancel = true
	ctx, cancel := context.WithCancel(context.Background())
	sender.duringSend = func(context.Context, testAlert) { cancel() }
	captureLog(t)

	runNotifyStageMayFail(t, ctx, db, sender, defaultNotifyConfig(), notifyNow)

	got := getOnlyAlertSend(t, db, job)
	if got.HTTPStatus != nullInt(200) || got.TelegramMessageID != nullInt(fakeMessageID(job)) || got.Error.Valid || got.IsSystemic {
		t.Errorf("row %+v, want status 200, the message id, no error, is_systemic 0", got)
	}
}

// The job leaves 'scored' while its alert is out: the stage keeps the new
// state, but the alert went out, so it has its row.
func TestAlertSends_SendDuringAStateChangeIsRecorded(t *testing.T) {
	db := newTestDB(t)
	job := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 8})
	sender := newFakeSender()
	sender.duringSend = func(context.Context, testAlert) {
		if _, err := db.Exec(`UPDATE applications SET state = 'new' WHERE job_id = ?`, job); err != nil {
			t.Error(err)
		}
	}
	captureLog(t)

	runNotifyStage(t, db, sender, defaultNotifyConfig(), notifyNow)

	if got := getOnlyAlertSend(t, db, job); got.TelegramMessageID != nullInt(fakeMessageID(job)) || got.Error.Valid {
		t.Errorf("row %+v, want a send that worked", got)
	}
}

// ---------------------------------------------------------------------------
// 5. The row is written last
// ---------------------------------------------------------------------------

// Without the table the row cannot be written: the alert is out, so the
// job is still 'notified', and the run stops with an error that says so.
func TestAlertSends_FailedRecordStillSavesTheJobAsNotified(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	if _, err := db.Exec(`DROP TABLE alert_sends`); err != nil {
		t.Fatal(err)
	}
	captureLog(t)

	err := callNotifyStage(context.Background(), db, newFakeSender(), defaultNotifyConfig(), notifyNow)

	if err == nil || !strings.Contains(err.Error(), "save send of job") {
		t.Errorf("err = %v, want the failed record", err)
	}
	wantScoreState(t, "job sent, record failed", getScoreStateRow(t, db, job), notifiedRow(notifyNow))
}

// A systemic error whose record fails still says why the run stopped.
func TestAlertSends_FailedRecordKeepsTheSystemicReason(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 7.8})
	if _, err := db.Exec(`DROP TABLE alert_sends`); err != nil {
		t.Fatal(err)
	}
	sender := newFakeSender()
	sender.failSystemic(job)
	captureLog(t)

	err := callNotifyStage(context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

	if err == nil || !strings.Contains(err.Error(), errFakeSendSystemic.Error()) || !strings.Contains(err.Error(), "save send of job") {
		t.Errorf("err = %v, want both the systemic error and the failed record", err)
	}
}

// When the applications row cannot be saved (a trigger refuses every
// update), the send still gets its row: a send that worked must show up
// when the next run sends it again.
func TestAlertSends_FailedJobSaveStillRecordsTheSend(t *testing.T) {
	tests := []struct {
		name      string
		sendError error // nil = the send works
	}{
		{name: "the send worked, saving 'notified' failed"},
		{name: "the send failed, saving the attempt failed", sendError: fmt.Errorf("message is too long (made up)")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newTestDB(t)
			job := addScoredJob(t, db, addScoreCompany(t, db), 1, notifyJob{overall: 8})
			if _, err := db.Exec(`CREATE TRIGGER refuse_updates BEFORE UPDATE ON applications
				BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`); err != nil {
				t.Fatal(err)
			}
			sender := newFakeSender()
			if test.sendError != nil {
				sender.failWith(job, test.sendError)
			}
			captureLog(t)

			err := callNotifyStage(context.Background(), db, sender, defaultNotifyConfig(), notifyNow)

			if err == nil || !strings.Contains(err.Error(), "refused by the test") {
				t.Errorf("err = %v, want the failed save", err)
			}
			if got := getOnlyAlertSend(t, db, job); got.Error.Valid != (test.sendError != nil) {
				t.Errorf("row %+v, want the send recorded as it ended", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 6. The debug run
// ---------------------------------------------------------------------------

// debugFormat stands in for telegram.DescribeAlert: it shows the fields the
// tests check.
func debugFormat(alert Alert) string {
	return fmt.Sprintf("debug text: job %d, %.1f, top fit %v, %s, %s", alert.JobID, alert.Overall, alert.IsTopFit, alert.Summary, alert.JobPageURL)
}

// debugNotifyConfig is the part of the config the debug run uses.
var debugNotifyConfig = NotifyConfig{TopOverall: 7.5, BaseURL: testBaseURL}

// tableCounts returns the row count of every table, to show that a run
// wrote nothing.
func tableCounts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	counts := map[string]int{}
	for _, table := range tables {
		counts[table] = countRows(t, db, table)
	}
	return counts
}

// The job is 'notified' already, where no stage would send it again, and
// has two scores rows: the newer one is shown.
func TestRunNotifyDebug_PrintsTheAlertOfTheNewestScoresRowAndWritesNothing(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoredJob(t, db, company, 1, notifyJob{overall: 5, state: "notified"})
	addScoresRow(t, db, job, 7.8, testCategoryValues, "Newer summary.", scoreJobTime(2)) // made up
	newest := getNewestScoresID(t, db, job)
	stateBefore := getScoreStateRow(t, db, job)
	countsBefore := tableCounts(t, db)
	var out bytes.Buffer

	err := RunNotifyDebug(context.Background(), db, job, debugNotifyConfig, debugFormat, &out)

	if err != nil {
		t.Fatalf("RunNotifyDebug: %v", err)
	}
	wantText := fmt.Sprintf("debug text: job %d, 7.8, top fit true, Newer summary., %s/jobs/%d", job, testBaseURL, job)
	for _, want := range []string{wantText, fmt.Sprintf("scores row:     %d", newest)} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, &out)
		}
	}
	if state := getScoreStateRow(t, db, job); state != stateBefore {
		t.Errorf("applications row %+v, want it unchanged %+v", state, stateBefore)
	}
	if counts := tableCounts(t, db); fmt.Sprint(counts) != fmt.Sprint(countsBefore) {
		t.Errorf("row counts changed:\n before %v\n after  %v", countsBefore, counts)
	}
}

func TestRunNotifyDebug_UnknownJobIsAnError(t *testing.T) {
	db := newTestDB(t)

	err := RunNotifyDebug(context.Background(), db, 42, debugNotifyConfig, debugFormat, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "job 42 not found") {
		t.Errorf("err = %v, want \"job 42 not found\"", err)
	}
}

func TestRunNotifyDebug_JobWithoutScoresRowIsAnError(t *testing.T) {
	db := newTestDB(t)
	company := addScoreCompany(t, db)
	job := addScoreJob(t, db, company, 1, scoreJob{state: "detailed"})
	var out bytes.Buffer

	err := RunNotifyDebug(context.Background(), db, job, debugNotifyConfig, debugFormat, &out)

	if err == nil || !strings.Contains(err.Error(), "no scores row") {
		t.Errorf("err = %v, want one that says the job has no scores row", err)
	}
	if out.Len() != 0 {
		t.Errorf("printed %q, want nothing", &out)
	}
}
