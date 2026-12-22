package match

// One alert per job posted in several cities (issue #68). Some companies
// post one job once per city, each posting with an ID of its own:
//
//	4812  GPU Engineer   Oslo        8.6 ─┐
//	4813  GPU Engineer   Sampleton   7.9 ─┼─▶ one message, built from 4812, naming all places
//	4814  GPU engineer   Testville   7.1 ─┘
//
// The same job = the same company, the same title (textKey) and nearly the
// same text (hasSameText). Not jobs.content_hash: it includes the location,
// and one changed word gives another hash.
//
// The rules and their tests are at the top of notify_group_test.go.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// alertedJobSilence is how long a job stays silent after its alert: a
// posting in a new city gets no message of its own in this time.
const alertedJobSilence = 30 * 24 * time.Hour

// minSameText is the share of the text (sameTextShare) that two postings of
// one job have in common at least. Measured on 41 pairs of real alerts with
// the same company and title: one job in two cities had 0.87 or more, two
// different jobs had 0.72 or less. Other jobs can lie closer to the line.
const minSameText = 0.8

// phraseWords is how many words in a row sameTextShare compares. Single words
// do not tell two jobs of one company apart: they share most of them.
const phraseWords = 3

// jobKey is the part of "the same job" that is quick to compare: postings
// with different keys are different jobs, postings with equal keys may be the
// same one. It is never stored, so textKey can change without a migration.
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

// hasSameText reports whether two job texts are nearly the same, so that a
// sentence about the city may differ. It cannot tell what differs: a small
// difference in the work counts as the same job too.
func hasSameText(a, b string) bool { return sameTextShare(a, b) >= minSameText }

// sameTextShare is how much of two texts is the same, from 0 to 1: the
// phrases both have, as a share of all their phrases. Two empty texts are the
// same: then only the title is left to compare.
func sameTextShare(a, b string) float64 {
	phrasesOfA, phrasesOfB := countPhrases(a), countPhrases(b)
	all, inBoth := 0, 0
	for phrase, count := range phrasesOfA {
		all += count
		inBoth += min(count, phrasesOfB[phrase])
	}
	for _, count := range phrasesOfB {
		all += count
	}
	if all == 0 {
		return 1
	}
	return 2 * float64(inBoth) / float64(all) // 2: inBoth counts a phrase once, all counts it in each text
}

// countPhrases counts the phrases of a text. One starts at each word and has
// phraseWords words, fewer at the end of the text:
//
//	"tune our GPU cluster"  → "tune our gpu", "our gpu cluster", "gpu cluster", "cluster"
//
// In Chinese, a clause without punctuation is one word. A short text then
// drops below minSameText sooner: one message too many, no lost job.
func countPhrases(text string) map[string]int {
	words := strings.Fields(textKey(text))
	counts := map[string]int{}
	for start := range words {
		end := min(start+phraseWords, len(words))
		counts[strings.Join(words[start:end], " ")]++
	}
	return counts
}

// groupSameJobs puts the postings of one job into one group. jobs come with
// the highest overall first, and so do the groups and the postings in them.
// A posting is compared with the best one of a group, not with all.
func groupSameJobs(jobs []scoredJob) []jobGroup {
	var groups []jobGroup
	indexesOf := map[jobKey][]int{} // the places in groups of the jobs with this key
	for _, job := range jobs {
		key := job.key()
		isSameJob := func(index int) bool { return hasSameText(groups[index][0].Text, job.Text) }
		if i := slices.IndexFunc(indexesOf[key], isSameJob); i >= 0 {
			index := indexesOf[key][i]
			groups[index] = append(groups[index], job)
			continue
		}
		indexesOf[key] = append(indexesOf[key], len(groups))
		groups = append(groups, jobGroup{job})
	}
	return groups
}

// key is the jobKey of the posting.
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

// joinAlertedJobs takes the postings out whose job had an alert in the last
// alertedJobSilence: they become 'notified' without a message (saveNotified).
// It returns the postings that still need one, in the same order, and how many
// it joined. Call it before groupSameJobs: each posting is compared with the
// alerted ones itself, so none is silenced only because its group is.
func joinAlertedJobs(ctx context.Context, db *sql.DB, jobs []scoredJob, now time.Time) (toSend []scoredJob, joined int, err error) {
	alertedJobs, err := loadAlertedJobs(ctx, db, now.Add(-alertedJobSilence))
	if err != nil {
		return nil, 0, err
	}
	for _, job := range jobs {
		sameKey := alertedJobs[job.key()]
		i := slices.IndexFunc(sameKey, func(alerted alertedJob) bool { return hasSameText(alerted.text, job.Text) })
		if i < 0 {
			toSend = append(toSend, job)
			continue
		}
		joinedNow, err := saveNotified(ctx, db, jobGroup{job}, sameKey[i].jobID, now.UTC().Format(time.RFC3339))
		if err != nil {
			return nil, joined, err
		}
		joined += joinedNow
	}
	return toSend, joined, nil
}

// alertedJob is one posting that had a message of its own.
type alertedJob struct {
	jobID int64  // jobs.id
	text  string // jobs.description
}

// loadAlertedJobs returns the postings that had an alert since the given
// time, by key, the newest alert first. reason IS NULL: a posting without a
// message of its own does not count, or each new city would make the silence
// longer. A delisted posting counts: the company may have put it up again
// under a new ID.
func loadAlertedJobs(ctx context.Context, db *sql.DB, since time.Time) (map[jobKey][]alertedJob, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT j.company_id, j.title, j.id, COALESCE(j.description, '')
		FROM applications a
		JOIN jobs j ON j.id = a.job_id
		WHERE a.state = ?
		  AND a.reason IS NULL
		  AND a.state_changed_at >= ?
		ORDER BY a.state_changed_at DESC, j.id DESC`, stateNotified, since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("notify: load alerted jobs: %w", err)
	}
	defer rows.Close()

	alertedJobs := map[jobKey][]alertedJob{}
	for rows.Next() {
		var companyID int64
		var title string
		var alerted alertedJob
		if err := rows.Scan(&companyID, &title, &alerted.jobID, &alerted.text); err != nil {
			return nil, fmt.Errorf("notify: load alerted jobs: scan: %w", err)
		}
		key := jobKey{companyID: companyID, title: textKey(title)}
		alertedJobs[key] = append(alertedJobs[key], alerted)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("notify: load alerted jobs: %w", err)
	}
	return alertedJobs, nil
}
