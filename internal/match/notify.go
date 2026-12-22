package match

// The notify stage (issue #41): each good job in state 'scored' goes to a
// Sender once; a send that worked moves the job to 'notified'. The rules
// and their tests are at the top of notify_test.go. A job posted in several
// cities goes out as one alert: notify_group.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"gogetjob/internal/store"
)

// maxNotifyAttempts is how many failed sends a job gets. After that the
// stage leaves it 'scored' and counts it as stuck, until its content
// changes (the upsert then sends it back to 'new').
const maxNotifyAttempts = 3

// Defaults of the notify.* keys in config.yaml, used when the file sets none.
const (
	DefaultNotifyMinOverall = 6.0 // a placeholder until a week of real scores shows where good jobs land
	DefaultNotifyTopOverall = 8.0 // 30 of the first 346 alerts reached it
	DefaultNotifyMaxPerRun  = 10  // sends in one run: a backlog never sends hundreds of messages at once
)

// ErrNotifySystemic means every job would fail the same way: stop the run,
// change no row. A Sender wraps it: fmt.Errorf("%w: ...", match.ErrNotifySystemic).
var ErrNotifySystemic = errors.New("send failure that every job would hit, stop the run")

// ErrNotifyUnclear means the send was refused, and the refusal does not say
// whether this alert or the chat is at fault (Telegram: an unknown 400).
// The next send decides (sendAlerts). A Sender wraps it like ErrNotifySystemic.
var ErrNotifyUnclear = errors.New("send refused, unclear whether by this alert or the chat")

// Sender delivers one alert. The Telegram client is the real one (#43);
// the tests use a fake (notify_fake_test.go). The rules for its error:
//
//	not caused by this alert → wraps ErrNotifySystemic: the run stops, no
//	                           attempt is counted. Network down, timeout,
//	                           5xx, 429, bad token, bot blocked, chat not found.
//	caused by this alert     → any other error: attempts + 1, its text saved in
//	                           applications.error. E.g. "message too long".
//	unclear                  → wraps ErrNotifyUnclear: the next send decides
//	                           which of the two lines above it is.
//
// So an outage never makes the best jobs stuck (3 failed sends, no reset).
// Send returns within a bounded time (its HTTP client has a timeout), and
// its error text never holds the bot token: it lands in the DB and the log.
//
// The facts come back with an error too, as far as the send got (#59):
// the stage records them in alert_sends.
type Sender interface {
	Send(ctx context.Context, alert Alert) (AlertSendFacts, error)
}

// AlertSendFacts are what one send gave to Telegram and got back: the
// alert_sends row of the send, without what the stage knows itself. Never
// the bot token or the chat id.
//
// Telegram can refuse the buttons; the Sender then sends the alert again with
// fewer of them. The facts are those of the last request.
type AlertSendFacts struct {
	MessageText       string // the exact text sent; "" = the send stopped before a text was built
	IsSilent          bool   // sent without a sound
	ButtonsJSON       string // the buttons as Telegram got them (inline_keyboard, a list of rows); "" = none
	ButtonsRefused    string // why Telegram refused the buttons, its own words; "" = it did not
	HTTPStatus        int    // status of Telegram's answer, e.g. 200; 0 = no answer came
	TelegramMessageID int64  // id of the message in the chat, from the answer; 0 = the send failed
}

// Alert is what the message about one job shows. The Sender chooses the
// layout.
type Alert struct {
	JobID          int64       // jobs.id
	Company        string      // companies.name
	Title          string      // jobs.title
	Location       string      // jobs.location; "" = unknown
	OtherLocations []string    // places only other postings of the job have (#68), highest overall first; nil = none
	EmploymentType string      // jobs.employment_type as the ATS writes it, e.g. "Full-time"; "" = unknown
	Hidden         bool        // the company hid the job from its public board (jobs.is_listed = 0)
	Overall        float64     // overall of the job's newest scores row, 0 to 10
	IsTopFit       bool        // overall reaches notify.top_overall: the alert stands out and rings
	Scores         AlertScores // the four category scores of that row
	Fits           string      // what speaks for the job, a few words (scores.fits); "" = nothing, or scored before #71
	Gap            string      // what speaks against it (scores.gap); "" = nothing, or scored before #71
	Summary        string      // the summary of that row (scores.reasoning), 1 or 2 lines: shown when Fits and Gap are ""
	PostingURL     string      // jobs.url: the posting on the company's board
	JobPageURL     string      // the job's page in the web UI (#42); "" when notify.base_url is not set
}

// AlertScores are the four category scores of one scores row, 0 to 10 each.
type AlertScores struct {
	TechFit      int
	RoleFit      int
	SeniorityFit int
	LocationFit  int
}

// NotifyConfig is what the notify stage needs for one run: the sender, as
// ScoreConfig holds the scorer, and the notify.* keys of config.yaml.
type NotifyConfig struct {
	Sender     Sender  // who delivers; nil = no sender yet (#43): the stage logs one line and does nothing
	MinOverall float64 // the lowest overall that gets an alert, e.g. 6.0
	TopOverall float64 // the lowest overall of a top fit, e.g. 8.0: its alert stands out and rings
	MaxPerRun  int     // most sends in one run, failed ones included, one per job whatever its cities; 0 = none
	BaseURL    string  // the web UI, e.g. "http://gogetjob.example.test:8080"; "" = alerts carry no job page link
}

// overallTolerance forgives the rounding of computeOverall at a threshold
// (min_overall, top_overall): scores 4, 10, 8, 2 with the default weights
// give 5.9999999999999991, not 6, and must still reach min_overall 6.
const overallTolerance = 1e-9

// scoredJob is one good job ready for a send, with its failed sends so far:
// one posting, so a job posted in four cities is four of them (jobGroup).
type scoredJob struct {
	CompanyID int64  // jobs.company_id
	Text      string // jobs.description; "" = none
	Attempts  int    // failed sends so far; always < maxNotifyAttempts
	ScoresID  int64  // the scores row the alert is built from: the job's newest
	Alert     Alert  // what the sender is given
}

// scoredJobCounts are the listed jobs in state 'scored' without progress, in
// three groups.
// Only the ready ones are loaded; the others need a count of their own.
type scoredJobCounts struct {
	below int // overall below the threshold: no send
	ready int // at or above the threshold, attempts < maxNotifyAttempts
	stuck int // at or above the threshold, attempts reached maxNotifyAttempts
}

// notifyCounts are the numbers of the summary log line that sendAlerts counts.
type notifyCounts struct {
	sent    int
	failed  int
	joined  int // postings saved as 'notified' with the message of another one
	waiting int // the other postings of a group whose send failed
}

// newestScoreJoin joins each job to its newest scores row: the one saved
// last (highest id). Older rows stay as history and decide nothing. The
// query must name applications "a" and the scores row is then "s".
const newestScoreJoin = `
	JOIN (SELECT job_id, MAX(id) AS id FROM scores GROUP BY job_id) newest ON newest.job_id = a.job_id
	JOIN scores s ON s.id = newest.id`

// hasNoProgress is true for a job the owner, or a later phase, has not
// started to work on (#72): only such a job gets an alert. The query must
// name applications "a".
const hasNoProgress = `NOT EXISTS (SELECT 1 FROM job_progress p WHERE p.job_id = a.job_id AND p.progress <> '` + string(store.ProgressNone) + `')`

// countScoredJobs counts the listed jobs in state 'scored' without progress
// by their newest overall and their failed sends (see scoredJobCounts).
func countScoredJobs(ctx context.Context, db *sql.DB, minOverall float64) (scoredJobCounts, error) {
	threshold := minOverall - overallTolerance
	var counts scoredJobCounts
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE s.overall < ?),
		       COUNT(*) FILTER (WHERE s.overall >= ? AND a.attempts < ?),
		       COUNT(*) FILTER (WHERE s.overall >= ? AND a.attempts >= ?)
		FROM applications a
		JOIN jobs j ON j.id = a.job_id`+newestScoreJoin+`
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		  AND `+hasNoProgress,
		threshold, threshold, maxNotifyAttempts, threshold, maxNotifyAttempts, stateScored).
		Scan(&counts.below, &counts.ready, &counts.stuck)
	if err != nil {
		return scoredJobCounts{}, fmt.Errorf("notify: count scored jobs: %w", err)
	}
	return counts, nil
}

// loadScoredJobs returns the ready jobs with their alerts, the highest
// overall first. A delisted job is left alone: nobody can apply to it. So is
// a job with progress: he knows it already. A hidden job (is_listed = 0) is
// loaded like any other.
func loadScoredJobs(ctx context.Context, db *sql.DB, cfg NotifyConfig) ([]scoredJob, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT j.company_id, COALESCE(j.description, ''), a.attempts, s.id, `+alertColumns+`
		FROM applications a
		JOIN jobs j      ON j.id = a.job_id
		JOIN companies c ON c.id = j.company_id`+newestScoreJoin+`
		WHERE a.state = ?
		  AND j.delisted_at IS NULL
		  AND `+hasNoProgress+`
		  AND a.attempts < ?
		  AND s.overall >= ?
		ORDER BY s.overall DESC, j.first_seen_at DESC, j.id DESC`,
		stateScored, maxNotifyAttempts, cfg.MinOverall-overallTolerance)
	if err != nil {
		return nil, fmt.Errorf("notify: load scored jobs: %w", err)
	}
	defer rows.Close()

	var jobs []scoredJob
	for rows.Next() {
		var job scoredJob
		var categoriesJSON string
		fields := append([]any{&job.CompanyID, &job.Text, &job.Attempts, &job.ScoresID}, alertFields(&job.Alert, &categoriesJSON)...)
		if err := rows.Scan(fields...); err != nil {
			return nil, fmt.Errorf("notify: load scored jobs: scan: %w", err)
		}
		if err := completeAlert(&job.Alert, categoriesJSON, cfg); err != nil {
			return nil, fmt.Errorf("notify: load scored jobs: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("notify: load scored jobs: %w", err)
	}
	return jobs, nil
}

// alertColumns are the columns of an Alert, in the order of alertFields.
// The query must name jobs "j", companies "c" and the scores row "s".
// COALESCE: a NULL location or employment type is missing data, read as "";
// fits and gap are NULL in a score made before #71.
const alertColumns = `j.id, c.name, j.title, COALESCE(j.location, ''), COALESCE(j.employment_type, ''), j.is_listed = 0,
		       s.overall, s.categories, COALESCE(s.fits, ''), COALESCE(s.gap, ''), s.reasoning, j.url`

// alertFields are the Scan targets of alertColumns. scores.categories goes
// to categoriesJSON: completeAlert decodes it.
func alertFields(alert *Alert, categoriesJSON *string) []any {
	return []any{&alert.JobID, &alert.Company, &alert.Title, &alert.Location, &alert.EmploymentType,
		&alert.Hidden, &alert.Overall, categoriesJSON, &alert.Fits, &alert.Gap, &alert.Summary, &alert.PostingURL}
}

// completeAlert fills what alertColumns cannot give directly: the four
// scores out of categoriesJSON, the job page URL from cfg.BaseURL, and
// whether overall reaches cfg.TopOverall.
func completeAlert(alert *Alert, categoriesJSON string, cfg NotifyConfig) error {
	scores, err := decodeAlertScores(categoriesJSON)
	if err != nil {
		return fmt.Errorf("job %d: %w", alert.JobID, err)
	}
	alert.Scores = scores
	alert.JobPageURL = jobPageURL(cfg.BaseURL, alert.JobID)
	alert.IsTopFit = alert.Overall >= cfg.TopOverall-overallTolerance
	return nil
}

// decodeAlertScores reads the four scores out of scores.categories, the
// answer's "categories" object as saveScore stores it.
func decodeAlertScores(categoriesJSON string) (AlertScores, error) {
	var categories ScoreCategories
	if err := json.Unmarshal([]byte(categoriesJSON), &categories); err != nil {
		return AlertScores{}, fmt.Errorf("decode scores.categories: %w", err)
	}
	return AlertScores{
		TechFit:      categories.TechFit.Score,
		RoleFit:      categories.RoleFit.Score,
		SeniorityFit: categories.SeniorityFit.Score,
		LocationFit:  categories.LocationFit.Score,
	}, nil
}

// jobPageURL is the job's page in the web UI: "http://gogetjob.example.test:8080"
// and job 42 give ".../jobs/42". A trailing "/" of baseURL is dropped.
// "" when baseURL is "": no web UI yet.
func jobPageURL(baseURL string, jobID int64) string {
	if baseURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/jobs/%d", strings.TrimRight(baseURL, "/"), jobID)
}

// sendRecord is one send that started: what it gave and got back, and how
// it ended. It becomes one alert_sends row (saveAlertSend).
type sendRecord struct {
	facts      AlertSendFacts
	duration   time.Duration // how long Send took
	err        error         // nil = the send worked
	isSystemic bool          // the error is not this alert's fault: no attempt was counted
}

// sendAlerts hands each group's alert to sender, one at a time, in the order
// given, and saves what each send did. The first line that fits wins:
//
//	the send worked              → the whole group 'notified' (saveSentAlert)
//	the run was cancelled        → rows unchanged, the run stops
//	a systemic error             → rows unchanged, the run stops
//	an unclear refusal           → see below
//	any other error              → the group stays 'scored'; its best posting,
//	                               the one sent: attempts + 1, error saved
//
// An unclear refusal (ErrNotifyUnclear) is the job's fault when the chat is
// shown to work: a send of this run reached it (worked, or failed for its
// own reason), before or right after the refusal.
//
//	a send before it reached the chat    → attempts + 1, the run goes on
//	else the next send reached the chat  → attempts + 1, the run goes on
//	else (next refused too, systemic,    → the chat is the likely reason: the
//	cancelled, or there is no next send)   refused rows unchanged, the run stops
//
// So one job whose text Telegram refuses holds back no other job, and a
// broken chat still makes no job stuck.
//
// A job that got progress since the load is taken out of its group (#72).
//
// In every line the send also gets its alert_sends row (saveAlertSend,
// #59). It is written last: if it fails, what the at-least-once rule and
// the attempts need is saved already. No send starts after a stop, so a
// stop makes no row for the jobs after it.
//
// It returns an error only when the run must stop (also after a database
// error); the counts are returned in every case.
func sendAlerts(ctx context.Context, db *sql.DB, groups []jobGroup, sender Sender, changedAt string) (notifyCounts, error) {
	var counts notifyCounts
	var refused *refusedSend // the send before this one, refused for an unclear reason; this send decides it
	chatWorks := false       // a send of this run reached the chat
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			stopErr := fmt.Errorf("notify: stopped: %w", err)
			return counts, errors.Join(stopErr, refused.saveAsNotItsFault(ctx, db, changedAt))
		}
		// Again, because the sends before this one can take a minute.
		group, err := dropJobsWithProgress(ctx, db, group)
		if err != nil {
			return counts, errors.Join(err, refused.saveAsNotItsFault(ctx, db, changedAt))
		}
		if len(group) == 0 {
			continue
		}
		job := group[0] // the best posting: the one that is sent
		alert := group.buildAlert()

		start := time.Now() // only for the duration: stored times come from the run's clock
		facts, sendErr := sender.Send(ctx, alert)
		record := sendRecord{facts: facts, duration: time.Since(start), err: sendErr}
		if facts.ButtonsRefused != "" {
			log.Printf("match: notify buttons refused job=%d, tried again with fewer of them: %s", alert.JobID, facts.ButtonsRefused)
		}
		isCancelled := ctx.Err() != nil && sendErr != nil
		isUnclear := !isCancelled && errors.Is(sendErr, ErrNotifyUnclear)
		reachedChat := sendErr == nil || (!isCancelled && !isUnclear && !errors.Is(sendErr, ErrNotifySystemic))

		// 1. Decide the refused send before. Its error is joined to this
		// send's below, so a failed save never skips saving this send.
		var refusedErr error
		switch {
		case refused != nil && reachedChat:
			refusedErr = refused.saveAsItsFault(ctx, db, &counts, changedAt)
		case refused != nil && isUnclear:
			// Two refusals in a row and no send that reached the chat: the chat.
			record.isSystemic = true
			stopErr := fmt.Errorf("notify: stopped: jobs %d and %d refused in a row, check the chat: %w", refused.group[0].Alert.JobID, alert.JobID, sendErr)
			return counts, errors.Join(stopErr, refused.saveAsNotItsFault(ctx, db, changedAt), saveAlertSend(context.WithoutCancel(ctx), db, job, record, changedAt))
		case refused != nil:
			refusedErr = refused.saveAsNotItsFault(ctx, db, changedAt) // this send stops the run below
		}
		refused = nil
		chatWorks = chatWorks || reachedChat

		// 2. This send.
		switch {
		case sendErr == nil:
			err = saveSentAlert(ctx, db, group, record, &counts, changedAt)
		case isCancelled:
			// The run was cancelled during the send (cron kill, Ctrl-C), so the
			// send failed: not this job's fault, no attempt is counted. The
			// request went out: WithoutCancel records it even now.
			record.isSystemic = true
			stopErr := fmt.Errorf("notify: stopped at job %d: %w", alert.JobID, ctx.Err())
			err = errors.Join(stopErr, saveAlertSend(context.WithoutCancel(ctx), db, job, record, changedAt))
		case errors.Is(sendErr, ErrNotifySystemic):
			// Every job would fail the same way: nothing is this job's fault.
			// Join: a failed record must not hide why the run stops.
			record.isSystemic = true
			stopErr := fmt.Errorf("notify: stopped at job %d: %w", alert.JobID, sendErr)
			err = errors.Join(stopErr, saveAlertSend(ctx, db, job, record, changedAt))
		case isUnclear && !chatWorks:
			refused = &refusedSend{group: group, record: record} // the next send decides
		default:
			// Its own failure, or an unclear refusal after a send that
			// reached the chat.
			err = saveJobSendFailure(ctx, db, group, record, &counts, changedAt)
		}
		if err := errors.Join(refusedErr, err); err != nil {
			return counts, err
		}
	}

	// 3. The last job was refused and no send reached the chat: unclear.
	if refused != nil {
		stopErr := fmt.Errorf("notify: stopped at job %d, refused and no send reached the chat: %w", refused.group[0].Alert.JobID, refused.record.err)
		return counts, errors.Join(stopErr, refused.saveAsNotItsFault(ctx, db, changedAt))
	}
	return counts, nil
}

// saveSentAlert saves a send that worked: the whole group 'notified'
// (saveNotified), then the alert_sends row of its best posting, the one
// sent. The alert is out, so both are saved even when the run is being
// cancelled; else the next run sends it again.
func saveSentAlert(ctx context.Context, db *sql.DB, group jobGroup, record sendRecord, counts *notifyCounts, changedAt string) error {
	job := group[0]
	joined, err := saveNotified(context.WithoutCancel(ctx), db, group, job.Alert.JobID, changedAt)
	if err != nil {
		// Join: the alert is out, so record it anyway; the next run
		// sends it again, and the record shows the double send.
		return errors.Join(err, saveAlertSend(context.WithoutCancel(ctx), db, job, record, changedAt))
	}
	counts.sent++
	counts.joined += joined
	return saveAlertSend(context.WithoutCancel(ctx), db, job, record, changedAt)
}

// refusedSend is a send refused for an unclear reason (ErrNotifyUnclear)
// whose outcome waits for the next send. Nothing of it is saved yet.
type refusedSend struct {
	group  jobGroup // its best posting, group[0], is the one that was sent
	record sendRecord
}

// saveAsItsFault saves the refusal as the job's own failure: the next send
// reached the chat, so the job's text is the likely reason. The refused
// request went out, so it is saved even when the run is being cancelled.
func (r *refusedSend) saveAsItsFault(ctx context.Context, db *sql.DB, counts *notifyCounts, changedAt string) error {
	return saveJobSendFailure(context.WithoutCancel(ctx), db, r.group, r.record, counts, changedAt)
}

// saveAsNotItsFault saves only the send's alert_sends row, with
// is_systemic = 1: the chat is the likely reason, so the rows of the group
// stay as they are. A nil r saves nothing.
func (r *refusedSend) saveAsNotItsFault(ctx context.Context, db *sql.DB, changedAt string) error {
	if r == nil {
		return nil
	}
	r.record.isSystemic = true
	return saveAlertSend(context.WithoutCancel(ctx), db, r.group[0], r.record, changedAt)
}

// saveJobSendFailure saves a send that failed for this job's own reason:
// attempts + 1 and the error of the posting that was sent (saveSendFailure),
// one log line, the alert_sends row. The other postings of the group wait.
func saveJobSendFailure(ctx context.Context, db *sql.DB, group jobGroup, record sendRecord, counts *notifyCounts, changedAt string) error {
	job := group[0]
	jobID := job.Alert.JobID
	if err := saveSendFailure(ctx, db, jobID, record.err, changedAt); err != nil {
		return errors.Join(err, saveAlertSend(ctx, db, job, record, changedAt))
	}
	counts.failed++
	counts.waiting += len(group) - 1
	log.Printf("match: notify failed job=%d attempt=%d of %d: %v", jobID, job.Attempts+1, maxNotifyAttempts, record.err)
	return saveAlertSend(ctx, db, job, record, changedAt)
}

// dropJobsWithProgress returns the group without the jobs that have progress
// now; empty when all have. A log line names each job it drops.
func dropJobsWithProgress(ctx context.Context, db *sql.DB, group jobGroup) (jobGroup, error) {
	var kept jobGroup
	for _, job := range group {
		hasProgress, err := loadHasProgress(ctx, db, job.Alert.JobID)
		if err != nil {
			return nil, err
		}
		if hasProgress {
			log.Printf("match: notify skipped job=%d: it got progress since the load", job.Alert.JobID)
			continue
		}
		kept = append(kept, job)
	}
	return kept, nil
}

// loadHasProgress reports whether the job has progress now (hasNoProgress).
func loadHasProgress(ctx context.Context, db *sql.DB, jobID int64) (hasProgress bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT NOT `+hasNoProgress+` FROM applications a WHERE a.job_id = ?`, jobID).Scan(&hasProgress)
	if err != nil {
		return false, fmt.Errorf("notify: load progress of job %d: %w", jobID, err)
	}
	return hasProgress, nil
}

// saveNotified moves the postings of a job whose alert went out to
// 'notified': attempts, error and last_failed_at cleared. alertedJobID is the
// posting the message was about; every other one gets the reason "same job as
// <alertedJobID>" and is counted in joined. Called only after the send
// worked: at least once. All in one transaction: the whole group or nothing.
//
// A posting that is no longer 'scored' (it changed since the load) is left as
// it is, and a log line says so.
func saveNotified(ctx context.Context, db *sql.DB, group jobGroup, alertedJobID int64, changedAt string) (joined int, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("notify: save job %d as notified: begin: %w", alertedJobID, err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	var logLines []string // printed after Commit
	for _, job := range group {
		jobID := job.Alert.JobID
		reason := "" // NULL: it had a message of its own (loadAlertedJobs)
		if jobID != alertedJobID {
			reason = fmt.Sprintf("same job as %d", alertedJobID)
		}
		// "AND state = stateScored": never overwrite a state set since the load.
		result, err := tx.ExecContext(ctx, `
			UPDATE applications
			SET state = ?, state_changed_at = ?, reason = ?, attempts = 0, error = NULL, last_failed_at = NULL
			WHERE job_id = ? AND state = ?`,
			stateNotified, changedAt, nullIfEmpty(reason), jobID, stateScored)
		if err != nil {
			return 0, fmt.Errorf("notify: save job %d as notified: %w", jobID, err)
		}
		movedRows, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("notify: save job %d as notified: %w", jobID, err)
		}
		switch {
		case movedRows == 0:
			logLines = append(logLines, fmt.Sprintf("match: notify alert of job=%d is out, but the state changed since the load: job=%d not saved as notified", alertedJobID, jobID))
		case reason != "":
			joined++
			logLines = append(logLines, fmt.Sprintf("match: notify joined job=%d: %s", jobID, reason))
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("notify: save job %d as notified: commit: %w", alertedJobID, err)
	}

	for _, line := range logLines {
		log.Print(line)
	}
	return joined, nil
}

// saveSendFailure records one failed send on the job's row: attempts + 1,
// error saved, last_failed_at = failedAt (migration 007's rule). The job
// stays 'scored' and state_changed_at stays: nothing about its state
// changed. At maxNotifyAttempts it is stuck.
func saveSendFailure(ctx context.Context, db *sql.DB, jobID int64, sendErr error, failedAt string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE applications
		SET attempts = attempts + 1, error = ?, last_failed_at = ?
		WHERE job_id = ? AND state = ?`,
		sendErr.Error(), failedAt, jobID, stateScored)
	if err != nil {
		return fmt.Errorf("notify: save failed send of job %d: %w", jobID, err)
	}
	return nil
}

// saveAlertSend records one send that started (#59): one alert_sends row
// with the text, sound and buttons, Telegram's answer, the error and the
// job's scores row. sentAt is the run's clock, the same for every send of
// the run. Never the bot token or the chat id: neither is in AlertSendFacts.
// Rules: alert_sends_test.go.
func saveAlertSend(ctx context.Context, db *sql.DB, job scoredJob, record sendRecord, sentAt string) error {
	var errorOrNull any // nil = NULL
	if record.err != nil {
		errorOrNull = record.err.Error()
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO alert_sends (job_id, sent_at, scores_id, message_text, http_status, telegram_message_id,
		                         error, is_systemic, duration_ms, is_silent, buttons, buttons_refused)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.Alert.JobID, sentAt, job.ScoresID, record.facts.MessageText, nullIfZero(int64(record.facts.HTTPStatus)),
		nullIfZero(record.facts.TelegramMessageID), errorOrNull, record.isSystemic, record.duration.Milliseconds(),
		record.facts.IsSilent, nullIfEmpty(record.facts.ButtonsJSON), nullIfEmpty(record.facts.ButtonsRefused))
	if err != nil {
		return fmt.Errorf("notify: save send of job %d: %w", job.Alert.JobID, err)
	}
	return nil
}

// nullIfZero returns nil (SQL NULL) for 0, else number: 0 means "none came".
func nullIfZero(number int64) any {
	if number == 0 {
		return nil
	}
	return number
}
