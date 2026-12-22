// Package match decides which jobs are worth scoring, scores them and
// alerts the good ones, in stages. Each stage reads the jobs waiting in one
// state and moves them to the next:
//
//	new ──RunPrefilter──▶ kept ──RunDetail──▶ detailed ──RunScore──▶ scored ──RunNotify──▶ notified
//	          │                                               │
//	          └──▶ filtered_out ◀── a clear "no" of the relevance check
//
// This file holds the states and the stage functions. The work of each
// stage is in its own file: prefilter.go, detail.go, score_stage.go and
// notify.go. relevance_stage.go is the first step of the scoring stage
// (#69). score.go is the real scorer (#39), relevance.go the real checker.
package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
)

// States of an applications row that the stages read or write
// (applications.state in the DB).
const (
	stateNew         = "new"          // waits to be judged
	stateKept        = "kept"         // passed the pre-filter: waits for its description
	stateDetailed    = "detailed"     // description is there: ready for scoring
	stateFilteredOut = "filtered_out" // dropped, with a reason
	stateScored      = "scored"       // has a scores row: ready for an alert
	stateNotified    = "notified"     // its alert went out; with a reason: the alert of another posting of the job (#68)
)

// RunPrefilter is the pre-filter stage: it runs decide on every job whose
// applications row is in state 'new' and writes the answer back.
//
//	drop → state 'filtered_out', reason saved
//	keep → state 'kept', reason NULL
//
// now is the run's clock, written to state_changed_at (UTC RFC 3339).
// All updates are one transaction: a failed run changes nothing, and the
// jobs stay 'new' for the next run. A second run finds no 'new' jobs.
func RunPrefilter(ctx context.Context, db *sql.DB, cfg PrefilterConfig, now time.Time) error {
	// Load first, write after: the rows are closed before the updates start.
	jobs, err := loadNewJobs(ctx, db)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("prefilter: begin: %w", err)
	}
	defer tx.Rollback() // does nothing after a successful Commit

	changedAt := now.UTC().Format(time.RFC3339)
	var dropLogLines []string             // one log line per drop, printed after Commit
	dropCountByReason := map[string]int{} // reason → number of jobs dropped by it
	for _, job := range jobs {
		result, reason := decide(job, cfg)
		newState := stateKept
		if result == decisionDrop {
			newState = stateFilteredOut
			dropCountByReason[reason]++
			dropLogLines = append(dropLogLines,
				fmt.Sprintf("match: prefilter drop job=%d title=%q reason=%s", job.ID, job.Title, reason))
		}
		// "AND state = stateNew": never overwrite a state set since the load.
		if _, err := tx.ExecContext(ctx, `
			UPDATE applications
			SET state = ?, reason = ?, state_changed_at = ?
			WHERE job_id = ? AND state = ?`,
			newState, nullIfEmpty(reason), changedAt, job.ID, stateNew); err != nil {
			return fmt.Errorf("prefilter: update job %d: %w", job.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("prefilter: commit: %w", err)
	}

	// Log only now: after a rollback the log must not show drops that
	// were never saved.
	for _, line := range dropLogLines {
		log.Print(line)
	}
	dropped := len(dropLogLines)
	log.Printf("match: prefilter checked=%d dropped=%d kept=%d%s",
		len(jobs), dropped, len(jobs)-dropped, formatTopReasons(dropCountByReason, topReasonCount))
	return nil
}

// RunDetail is the detail stage: it makes sure every listed job in state
// 'kept' has its description, then moves it to 'detailed'. First, stuck
// jobs whose wait is over get new tries (resetStuckJobs). Then two passes:
//
//  1. Jobs that need no request (the list had the description, or the
//     stored detail is still fresh): 'detailed', all in one transaction.
//  2. Jobs that need a request, companies and ATSs taking turns
//     (orderInTurns), at most cfg.MaxPerRun requests, one at a time with
//     a pause of cfg.RequestDelay between two, until cfg.TimeBudget is
//     used up. See fetchDetails for what each answer does.
//
// now is the run's clock, written to state_changed_at and
// detail_fetched_at (UTC RFC 3339). No transaction is open during a
// request. A failed request is the job's problem and is saved on its row;
// only a DB error, or a cancelled ctx, stops the stage and is returned.
//
// It logs one summary line:
//
//	match: detail checked=N fetched=N dropped=N failed=N waiting=N stuck=N
//
//	checked  jobs loaded: 'kept' and still listed
//	fetched  requests that worked; the job is now 'detailed' (or dropped)
//	dropped  of the fetched jobs: those whose new employment type or location
//	         the pre-filter drops; now 'filtered_out' with its reason
//	failed   requests that failed; attempts + 1 (a rate limit is not counted)
//	waiting  no request this run: the cap or the time budget was used up, or
//	         its host was stopped (a 429, or cfg.HostFailuresInARow failures in a row)
//	stuck    no request: attempts reached maxDetailAttempts, and the last
//	         failure is less than stuckWait ago
//
// Not counted: jobs that needed no request, and the one job per host whose
// request was answered with a rate limit.
func RunDetail(ctx context.Context, db *sql.DB, cfg DetailConfig, now time.Time) error {
	resetJobs, err := resetStuckJobs(ctx, db, now)
	if err != nil {
		return err
	}
	if resetJobs > 0 {
		log.Printf("match: detail stuck jobs reset=%d: their last failure is %.0f h old or more; they get %d new tries",
			resetJobs, stuckWait.Hours(), maxDetailAttempts)
	}

	// Load first, write after: the rows are closed before the updates start.
	jobs, err := loadKeptJobs(ctx, db)
	if err != nil {
		return err
	}
	changedAt := now.UTC().Format(time.RFC3339)

	// 1. No request needed.
	jobsToFetch, jobsReady := splitByNeedsRequest(jobs, cfg.Sources)
	if err := markDetailed(ctx, db, jobsReady, changedAt); err != nil {
		return err
	}

	// 2. One request per job.
	counts, err := fetchDetails(ctx, db, orderInTurns(jobsToFetch), cfg, changedAt)
	log.Printf("match: detail checked=%d fetched=%d dropped=%d failed=%d waiting=%d stuck=%d",
		len(jobs), counts.fetched, counts.dropped, counts.failed, counts.waiting, counts.stuck)
	return err
}

// RunScore is the scoring stage. First the relevance check, unless it is
// switched off (cfg.Relevance.Checker nil): runRelevanceCheck drops the jobs
// that are clearly not worth a scoring call. Jobs without a verdict wait.
//
// Then the listed jobs left in state 'detailed' go to cfg.Scorer, one call
// per job: a "yes" of the relevance check first, then highest rank
// (cfg.BoostWords, see rankJob), then newest (compareScoreOrder). At most
// cfg.MaxPerRun calls, and at most cfg.MaxPerDay calls in 24 hours, failed
// ones included (allowedCalls). A job with maxScoreAttempts
// failed calls gets no call: it is stuck. See scoreJobs for what each answer
// does. A systemic error (ErrScoreSystemic) stops the run: no call starts
// after it (callForJobs says what "after" means), and RunScore returns it,
// so the poll ends with an error you can see. The same error in the
// relevance check stops only the check: the jobs that have passed are still
// scored, and RunScore returns the error.
//
// cfg.Scorer nil means there is no scorer (no API key): one log line,
// nothing else, no error. now is the run's clock: it says which calls
// count for the cap per day, and it is written to state_changed_at,
// last_failed_at, scores.created_at, unscored_calls.called_at,
// score_calls.called_at and score_prompts.first_used_at (UTC RFC 3339).
// No transaction is open during a call. First it deletes the score_calls
// rows older than cfg.KeepCallsDays days; every call it sends gets one
// (saveScoreCall, #58).
//
// It logs one summary line, also after a stop:
//
//	match: score checked=N scored=N failed=N waiting=N stuck=N quotes_removed=N tokens in=N cached=N out=N
//
//	checked         listed jobs in state 'detailed': ready ones (they passed
//	                the relevance check, or it is off) and stuck ones
//	scored          answers that passed the checks; the job is now 'scored'
//	failed          failed calls and answers that failed a check; attempts + 1
//	waiting         ready jobs the caps kept out of this run
//	stuck           no call: attempts reached maxScoreAttempts
//	quotes_removed  quotes of the scored answers that are not in the job text
//	tokens          in (cached ones included), cached, out: of the scored answers
//
// Jobs left over after a stop are in no counter: the returned error says why.
func RunScore(ctx context.Context, db *sql.DB, cfg ScoreConfig, now time.Time) error {
	if cfg.Scorer == nil {
		log.Print("match: score skipped: no scorer configured")
		return nil
	}

	if err := deleteOldScoreCalls(ctx, db, cfg.KeepCallsDays, now); err != nil {
		return err
	}
	if cfg.Relevance.Checker == nil {
		return scoreQueue(ctx, db, cfg, queueAll, now)
	}
	checkErr := runRelevanceCheck(ctx, db, cfg, now.UTC().Format(time.RFC3339))
	if checkErr != nil && !errors.Is(checkErr, ErrScoreSystemic) {
		return checkErr // the database failed, or the run was cancelled
	}
	return errors.Join(checkErr, scoreQueue(ctx, db, cfg, queueChecked, now))
}

// scoreQueue sends the jobs of queue to the scorer, within the caps, and
// logs the summary line: the part of RunScore after the relevance check.
func scoreQueue(ctx context.Context, db *sql.DB, cfg ScoreConfig, queue jobQueue, now time.Time) error {
	ready, stuck, err := countDetailedJobs(ctx, db, queue)
	if err != nil {
		return err
	}
	allowed, err := allowedCalls(ctx, db, cfg, now)
	if err != nil {
		return err
	}
	if len(cfg.BoostWords) == 0 {
		log.Print("match: score order=newest: no boost words; add boost: to the word list file to score likely matches first")
	}
	// Load first, call after: the rows are closed before the first call.
	jobs, err := loadDetailedJobs(ctx, db, queue, allowed, cfg.BoostWords)
	if err != nil {
		return err
	}

	counts, err := scoreJobs(ctx, db, jobs, cfg, now.UTC().Format(time.RFC3339))
	// max: a job can turn 'detailed' between the count and the load.
	waiting := max(0, ready-len(jobs))
	log.Printf("match: score checked=%d scored=%d failed=%d waiting=%d stuck=%d quotes_removed=%d tokens in=%d cached=%d out=%d",
		ready+stuck, counts.scored, counts.failed, waiting, stuck, counts.quotesRemoved,
		counts.tokensIn, counts.tokensCached, counts.tokensOut)
	return err
}

// RunNotify is the notify stage: it hands each listed job in state
// 'scored' whose newest scores row has overall >= cfg.MinOverall to
// cfg.Sender: the cfg.MaxPerRun jobs with the highest overall, the best one
// last, because the last message in the chat is the first one he sees (#71).
// When a run stops in the middle, the best one waits for the next run.
// A job posted in several cities is one alert and counts once for the cap;
// a new city of a job alerted in the last 30 days gets none (#68, see
// notify_group.go).
// A job with progress (#72) gets no alert and waits in 'scored'.
// A job with maxNotifyAttempts failed sends gets none: it is stuck. See
// sendAlerts for what each send does.
//
// At least once: a job is saved as 'notified' only after its send worked.
// A crash between the two sends it again next run; the other order could
// lose an alert. A systemic error (ErrNotifySystemic), an unclear refusal
// (ErrNotifyUnclear) while no send reached the chat, or a cancelled run
// stops the run, and RunNotify returns it, so the poll ends with an error
// you can see.
//
// Every send that started also leaves one alert_sends row (#59), failed
// ones included.
//
// cfg.Sender nil means there is no sender yet (#43): one log line, nothing
// else, no error. now is the run's clock, written to state_changed_at
// (UTC RFC 3339). No transaction is open during a send.
//
// It logs one summary line, also after a stop during the sends:
//
//	match: notify checked=N sent=N failed=N below=N waiting=N stuck=N joined=N
//
//	checked  listed jobs in state 'scored' without progress; each posting is
//	         one, here and in the numbers below
//	sent     sends that worked; the job is now 'notified' (unless its state
//	         changed during the send: then a log line says so)
//	failed   sends that failed for this job; attempts + 1
//	below    overall below cfg.MinOverall: no send, the job waits in 'scored'
//	waiting  good jobs left for the next run: the cap kept them out, or the send
//	         of their group failed
//	stuck    good jobs with maxNotifyAttempts failed sends: no send
//	joined   good jobs without a message of their own, now 'notified': another
//	         posting of the same job has it, in this run or in the last 30 days
//
// Jobs left over after a stop are in no counter: the returned error says why.
// A job that got progress during the run is only in checked, and a log line
// says so.
func RunNotify(ctx context.Context, db *sql.DB, cfg NotifyConfig, now time.Time) error {
	if cfg.Sender == nil {
		log.Print("match: notify skipped: no sender configured")
		return nil
	}

	scoredCounts, err := countScoredJobs(ctx, db, cfg.MinOverall)
	if err != nil {
		return err
	}
	// Load first, send after: the rows are closed before the first send.
	jobs, err := loadScoredJobs(ctx, db, cfg)
	if err != nil {
		return err
	}
	jobs, joined, err := joinAlertedJobs(ctx, db, jobs, now)
	if err != nil {
		return err
	}
	groups := groupSameJobs(jobs)

	// The cap keeps the best groups; the best one goes out last.
	sendsAllowed := min(len(groups), max(0, cfg.MaxPerRun))
	groupsToSend, groupsWaiting := groups[:sendsAllowed], groups[sendsAllowed:]
	slices.Reverse(groupsToSend)

	sendCounts, err := sendAlerts(ctx, db, groupsToSend, cfg.Sender, now.UTC().Format(time.RFC3339))
	log.Printf("match: notify checked=%d sent=%d failed=%d below=%d waiting=%d stuck=%d joined=%d",
		scoredCounts.below+scoredCounts.ready+scoredCounts.stuck, sendCounts.sent, sendCounts.failed,
		scoredCounts.below, countPostings(groupsWaiting)+sendCounts.waiting, scoredCounts.stuck, joined+sendCounts.joined)
	return err
}
