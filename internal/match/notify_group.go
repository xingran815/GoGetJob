package match

// One alert per job posted in several cities (issue #68). Some companies
// post one job once per city, each posting with an ID of its own:
//
//	4812  GPU Engineer   Oslo        8.6 ─┐
//	4813  GPU Engineer   Sampleton   7.9 ─┼─▶ one message, built from 4812, naming all places
//	4814  GPU engineer   Testville   7.1 ─┘
//
// The rules and their tests are at the top of notify_group_test.go.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// alertedJobSilence is how long a job stays silent after its alert: a
// posting in a new city gets no message of its own in this time.
const alertedJobSilence = 30 * 24 * time.Hour

// jobKey says which postings are the same job: equal keys. It is never
// stored, so textKey can change without a migration.
type jobKey struct {
	companyID int64
	title     string // textKey of jobs.title
}

// jobGroup is the ready postings of one job, the highest overall first;
// never empty. It gets one message, built from the first.
type jobGroup []scoredJob

// textKey is the words and numbers of a text in lowercase, so texts that
// differ only in case, punctuation or spaces have the same key:
//
//	"Full-Stack Engineer (GPU)"  → "full stack engineer gpu"
//	"Full Stack  Engineer, GPU"  → "full stack engineer gpu"
//	"C++ Engineer"               → "c++ engineer"
//
// Punctuation separates words: without it, "Engineer I/II" would be "Engineer
// III", and one of two jobs would get no alert. The price is that "Back-End"
// and "Backend" are two. "+" and "#" stay: C++, C# and C are three languages.
func textKey(text string) string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '+' && r != '#'
	})
	return strings.Join(words, " ")
}

// groupSameJobs puts the postings of one job into one group. jobs come with
// the highest overall first, and so do the groups and the postings in them.
func groupSameJobs(jobs []scoredJob) []jobGroup {
	var groups []jobGroup
	indexOf := map[jobKey]int{} // the job's place in groups
	for _, job := range jobs {
		index, isKnown := indexOf[job.key()]
		if !isKnown {
			index = len(groups)
			indexOf[job.key()] = index
			groups = append(groups, nil)
		}
		groups[index] = append(groups[index], job)
	}
	return groups
}

// key says which other postings are the same job as this one.
func (job scoredJob) key() jobKey {
	return jobKey{companyID: job.CompanyID, title: textKey(job.Alert.Title)}
}

// buildAlert is the alert of the group: the one of its best posting, with
// the places of the others. One location text can hold several places ("Oslo;
// Hybrid"); each place is named once.
func (group jobGroup) buildAlert() Alert {
	alert := group[0].Alert
	isNamed := map[string]bool{"": true} // textKey of each place so far
	for place := range strings.SplitSeq(alert.Location, ";") {
		isNamed[textKey(place)] = true
	}
	for _, job := range group[1:] {
		for place := range strings.SplitSeq(job.Alert.Location, ";") {
			if key := textKey(place); !isNamed[key] {
				isNamed[key] = true
				alert.OtherLocations = append(alert.OtherLocations, strings.TrimSpace(place))
			}
		}
	}
	return alert
}

// countPostings is how many postings the groups have together.
func countPostings(groups []jobGroup) int {
	count := 0
	for _, group := range groups {
		count += len(group)
	}
	return count
}

// joinAlertedJobs takes the groups out whose job had an alert in the last
// alertedJobSilence: their postings become 'notified' without a message
// (saveNotified). It returns the groups that still need one, in the same
// order, and how many postings it joined.
func joinAlertedJobs(ctx context.Context, db *sql.DB, groups []jobGroup, now time.Time) (toSend []jobGroup, joined int, err error) {
	alertedJobs, err := loadAlertedJobs(ctx, db, now.Add(-alertedJobSilence))
	if err != nil {
		return nil, 0, err
	}
	for _, group := range groups {
		alertedJobID, isAlerted := alertedJobs[group[0].key()]
		if !isAlerted {
			toSend = append(toSend, group)
			continue
		}
		joinedNow, err := saveNotified(ctx, db, group, alertedJobID, now.UTC().Format(time.RFC3339))
		if err != nil {
			return nil, joined, err
		}
		joined += joinedNow
	}
	return toSend, joined, nil
}

// loadAlertedJobs returns the jobs that had an alert since the given time,
// each with the jobs.id of the posting its newest message was about. reason
// IS NULL: a posting without a message of its own does not count, or each new
// city would make the silence longer. A delisted posting counts: the company
// may have put it up again under a new ID.
func loadAlertedJobs(ctx context.Context, db *sql.DB, since time.Time) (map[jobKey]int64, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT j.company_id, j.title, j.id
		FROM applications a
		JOIN jobs j ON j.id = a.job_id
		WHERE a.state = ?
		  AND a.reason IS NULL
		  AND a.state_changed_at >= ?
		ORDER BY a.state_changed_at, j.id`, stateNotified, since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("notify: load alerted jobs: %w", err)
	}
	defer rows.Close()

	alertedJobs := map[jobKey]int64{}
	for rows.Next() {
		var companyID, jobID int64
		var title string
		if err := rows.Scan(&companyID, &title, &jobID); err != nil {
			return nil, fmt.Errorf("notify: load alerted jobs: scan: %w", err)
		}
		alertedJobs[jobKey{companyID: companyID, title: textKey(title)}] = jobID // the newest comes last and stays
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("notify: load alerted jobs: %w", err)
	}
	return alertedJobs, nil
}
