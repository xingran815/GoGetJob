package store

// Rules of the answers to a job (issue #73), checked here:
//
//   - Every answer adds one row; the newest row of the job counts.
//   - A Telegram tap is saved once, however often Telegram delivers it.
//   - An unknown job and an unknown verdict save nothing.
//   - docs/queries/feedback.sql counts alerts, each with the newest answer
//     of its job, and knows the reasons of DislikeReasons (issue #116).
//
// All data here is made up.

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

var answeredAt = time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)

// addJobs adds one company with jobs 1 to count.
func addJobs(t *testing.T, db *sql.DB, count int) {
	t.Helper()
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'greenhouse', 'acme')`)
	for id := 1; id <= count; id++ {
		mustExec(t, db, `INSERT INTO jobs (id, company_id, source_job_id, title, url, content_hash, first_seen_at, last_seen_at)
			VALUES (?, 1, ?, 't', 'u', 'h', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`, id, fmt.Sprint(id))
	}
}

func mustSaveFeedback(t *testing.T, db *sql.DB, feedback Feedback) {
	t.Helper()
	if err := SaveFeedback(t.Context(), db, feedback, answeredAt); err != nil {
		t.Fatalf("SaveFeedback(%+v): %v", feedback, err)
	}
}

func countFeedback(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM feedback`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestFeedback_NewestAnswerCounts(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 2)

	newest, err := LoadNewestFeedback(t.Context(), db, 1)
	if err != nil || newest != nil {
		t.Fatalf("before the first answer: %+v, %v; want nil, nil", newest, err)
	}

	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictLike})
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictDislike, Reason: "wrong level"})
	mustSaveFeedback(t, db, Feedback{JobID: 2, Verdict: VerdictLike}) // another job, later

	newest, err = LoadNewestFeedback(t.Context(), db, 1)
	want := &Feedback{JobID: 1, Verdict: VerdictDislike, Reason: "wrong level", CreatedAt: "2026-12-05T09:30:00Z"}
	if err != nil || !reflect.DeepEqual(newest, want) {
		t.Errorf("newest = %+v, %v; want %+v", newest, err, want)
	}
	if count := countFeedback(t, db); count != 3 {
		t.Errorf("feedback has %d rows, want 3: one per answer", count)
	}
}

func TestSaveFeedback_TapIsSavedOnce(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)
	like := Feedback{JobID: 1, Verdict: VerdictLike, TelegramCallbackID: "tap-1"}

	mustSaveFeedback(t, db, like)
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictDislike}) // the job page, in between
	mustSaveFeedback(t, db, like)                                        // delivered again

	if count := countFeedback(t, db); count != 2 {
		t.Errorf("feedback has %d rows, want 2: the tap once, and the job page's answer", count)
	}
	if newest, err := LoadNewestFeedback(t.Context(), db, 1); err != nil || newest.Verdict != VerdictDislike {
		t.Errorf("newest = %+v, %v; want the later dislike: an old tap must not win again", newest, err)
	}
}

func TestSaveFeedback_WhatCannotBeRightSavesNothing(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 1)

	err := SaveFeedback(t.Context(), db, Feedback{JobID: 99, Verdict: VerdictLike, TelegramCallbackID: "tap-1"}, answeredAt)
	if !errors.Is(err, ErrUnknownJob) {
		t.Errorf("job 99: err = %v, want ErrUnknownJob", err)
	}
	err = SaveFeedback(t.Context(), db, Feedback{JobID: 1, Verdict: "love", TelegramCallbackID: "tap-2"}, answeredAt)
	if err == nil || errors.Is(err, ErrUnknownJob) {
		t.Errorf("verdict love: err = %v, want the CHECK to refuse it", err)
	}
	if count := countFeedback(t, db); count != 0 {
		t.Errorf("feedback has %d rows, want none", count)
	}
}

func TestJoinReason(t *testing.T) {
	tests := []struct{ reason, details, want string }{
		{"wrong place", "only on site", "wrong place: only on site"},
		{"wrong place", "", "wrong place"},
		{"", "only on site", "only on site"},
		{"", "", ""},
	}
	for _, test := range tests {
		if got := JoinReason(test.reason, test.details); got != test.want {
			t.Errorf("JoinReason(%q, %q) = %q, want %q", test.reason, test.details, got, test.want)
		}
	}
}

func TestDislikeReason(t *testing.T) {
	tests := []struct{ verdict, reason, want string }{
		{VerdictDislike, "wrong place", "wrong place"},
		{VerdictDislike, "wrong place: only on site", "wrong place"},
		{VerdictDislike, "other: pay: too low", "other"},
		{VerdictDislike, "", ""},
		// --- own words that only look like a reason ---
		{VerdictDislike, "otherwise fine", ""},
		{VerdictDislike, "the wrong place: too far", ""},
		// --- a like has none, whatever its details say ---
		{VerdictLike, "wrong place: but remote", ""},
	}
	for _, test := range tests {
		if got := (Feedback{Verdict: test.verdict, Reason: test.reason}).DislikeReason(); got != test.want {
			t.Errorf("%s %q: reason = %q, want %q", test.verdict, test.reason, got, test.want)
		}
	}
}

// 013 on a database that already holds an answer, written by hand.
func TestMigrate013_FeedbackOnADatabaseWithRows(t *testing.T) {
	db := openDBBefore(t, "migrations/013")
	addJobs(t, db, 1)
	mustExec(t, db, `INSERT INTO feedback (job_id, verdict, reason, created_at) VALUES (1, 'dislike', 'by hand', '2026-12-04T00:00:00Z')`)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (013): %v", err)
	}

	newest, err := LoadNewestFeedback(t.Context(), db, 1)
	want := &Feedback{JobID: 1, Verdict: VerdictDislike, Reason: "by hand", CreatedAt: "2026-12-04T00:00:00Z"}
	if err != nil || !reflect.DeepEqual(newest, want) {
		t.Errorf("the old row = %+v, %v; want %+v", newest, err, want)
	}
}

// ---------------------------------------------------------------------------
// docs/queries/feedback.sql
// ---------------------------------------------------------------------------

// runQueryFile runs every SELECT of a file in docs/queries and returns the
// rows of each as text, "a|b|c". Lines that start with "." are commands of
// the sqlite3 program and are left out; a ";" ends a query.
func runQueryFile(t *testing.T, db *sql.DB, fileName string) [][]string {
	t.Helper()
	data, err := os.ReadFile("../../docs/queries/" + fileName)
	if err != nil {
		t.Fatal(err)
	}
	var sqlLines []string
	for line := range strings.Lines(string(data)) {
		if !strings.HasPrefix(line, ".") && !strings.HasPrefix(line, "--") {
			sqlLines = append(sqlLines, line)
		}
	}
	var results [][]string
	for query := range strings.SplitSeq(strings.Join(sqlLines, ""), ";") {
		if strings.TrimSpace(query) != "" {
			results = append(results, queryAsText(t, db, query))
		}
	}
	return results
}

func queryAsText(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%v in:\n%s", err, query)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		values, targets := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		texts := make([]string, len(values))
		for i, value := range values {
			texts[i] = value.String
		}
		lines = append(lines, strings.Join(texts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestFeedbackQuery_CountsTheNewestAnswerPerAlert(t *testing.T) {
	db := openTestDB(t)
	addJobs(t, db, 11)
	addAlert := func(jobID int64, overall float64, sendError any) {
		t.Helper()
		mustExec(t, db, `INSERT INTO scores (job_id, overall, categories, reasoning, model, prompt_version) VALUES (?, ?, '{}', 'r', 'm', 'p')`, jobID, overall)
		mustExec(t, db, `INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, error, duration_ms)
			VALUES (?, '2026-12-05T08:00:00Z', (SELECT MAX(id) FROM scores), 'text', ?, 1)`, jobID, sendError)
	}

	// Job 1: like, then dislike, then a reason. Only the last row counts.
	addAlert(1, 8.6, nil)
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictLike})
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictDislike})
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictDislike, Reason: "wrong level"})
	// Job 2: alerted twice, one answer. It counts once, with the newest alert.
	addAlert(2, 7.1, nil)
	addAlert(2, 8.5, nil)
	mustSaveFeedback(t, db, Feedback{JobID: 2, Verdict: VerdictLike})
	// Job 3: 5.9999999999999991 is how 6.0 can come out of the weights.
	addAlert(3, 5.9999999999999991, nil)
	mustSaveFeedback(t, db, Feedback{JobID: 3, Verdict: VerdictLike, Reason: "nice team"})
	// Jobs 4 and 5: the same range, own words and no reason.
	addAlert(4, 6.4, nil)
	mustSaveFeedback(t, db, Feedback{JobID: 4, Verdict: VerdictDislike, Reason: "too much travel"})
	addAlert(5, 6.49, nil)
	mustSaveFeedback(t, db, Feedback{JobID: 5, Verdict: VerdictDislike})
	// Job 6: no answer yet.
	addAlert(6, 7.2, nil)
	// Job 7: the alert never arrived. Job 8: no alert at all.
	addAlert(7, 7.3, "telegram: made-up error")
	mustSaveFeedback(t, db, Feedback{JobID: 7, Verdict: VerdictLike})
	mustSaveFeedback(t, db, Feedback{JobID: 8, Verdict: VerdictLike})
	// Jobs 9 to 11: the other three reasons of Telegram.
	for i, reason := range []string{"wrong work", "wrong place", "other"} {
		jobID := int64(9 + i)
		addAlert(jobID, 9.1, nil)
		mustSaveFeedback(t, db, Feedback{JobID: jobID, Verdict: VerdictDislike, Reason: reason})
	}

	got := runQueryFile(t, db, "feedback.sql")

	want := [][]string{
		// alerts|answered|liked|liked_percent
		{"9|8|2|25"},
		// score_from|alerts|answered|liked|liked_percent
		{"9.0|3|3|0|0", "8.5|2|2|1|50", "7.0|1|0|0|", "6.0|3|3|1|33"},
		// reason|disliked
		{"no reason given|1", "other|1", "own words|1", "wrong level|1", "wrong place|1", "wrong work|1"},
		// job_id|why|details
		{"4|own words|too much travel"},
		// liked|disliked, jobs without an alert
		{"2|0"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows:\n got  %q\n want %q", got, want)
	}
}

func TestFeedbackQuery_CountsAReasonWithDetailsUnderThatReason(t *testing.T) {
	db := openTestDB(t)
	answers := []struct{ reason, wantWhy, wantDetails string }{
		// --- a reason, alone and with details ---
		{"wrong place", "wrong place", ""},
		{"wrong place: only on site", "wrong place", "only on site"},
		{"other: pay: too low", "other", "pay: too low"},
		// --- own words that only look like a reason ---
		{"otherwise fine", "own words", "otherwise fine"},
		{"the wrong place: too far", "own words", "the wrong place: too far"},
	}
	addJobs(t, db, len(answers))
	var wantDetails []string
	for i, answer := range answers {
		jobID := int64(i + 1)
		mustExec(t, db, `INSERT INTO scores (id, job_id, overall, categories, reasoning, model, prompt_version) VALUES (?, ?, 8, '{}', 'r', 'm', 'p')`, jobID, jobID)
		mustExec(t, db, `INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, duration_ms) VALUES (?, '2026-12-05T08:00:00Z', ?, 'text', 1)`, jobID, jobID)
		mustSaveFeedback(t, db, Feedback{JobID: jobID, Verdict: VerdictDislike, Reason: answer.reason})
		if answer.wantDetails != "" {
			wantDetails = append(wantDetails, fmt.Sprintf("%d|%s|%s", jobID, answer.wantWhy, answer.wantDetails))
		}
	}

	results := runQueryFile(t, db, "feedback.sql")

	if want := []string{"own words|2", "wrong place|2", "other|1"}; !reflect.DeepEqual(results[2], want) {
		t.Errorf("per reason = %q, want %q", results[2], want)
	}
	if !reflect.DeepEqual(results[3], wantDetails) {
		t.Errorf("details = %q, want %q", results[3], wantDetails)
	}
}

// The query file cannot use the Go list, so it repeats it. A reason that is
// only in one of them fails here.
func TestFeedbackQuery_KnowsTheReasonsOfDislikeReasons(t *testing.T) {
	data, err := os.ReadFile("../../docs/queries/feedback.sql")
	if err != nil {
		t.Fatal(err)
	}
	lists := regexp.MustCompile(`reasons\(name\) AS \(\n  VALUES (.*)`).FindAllStringSubmatch(string(data), -1)
	if len(lists) != 2 {
		t.Fatalf("%d lists of reasons, want 2: one per query that needs it", len(lists))
	}
	want := "('" + strings.Join(DislikeReasons(), "'), ('") + "')"
	for _, list := range lists {
		if list[1] != want {
			t.Errorf("reasons in the query = %s, want %s", list[1], want)
		}
	}
}
