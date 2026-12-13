// Package telegram sends job alerts to the owner's phone through a Telegram
// bot (issue #43). The notify stage (#41, match.RunNotify) decides which job
// gets an alert; this package only turns one match.Alert into a message and
// sends it.
package telegram

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"gogetjob/internal/match"
)

// maxMessageLength is Telegram's limit for one message: 4,096 characters,
// counted as UTF-16 code units (an emoji like 🚀 counts as 2).
const maxMessageLength = 4096

// cutMark ends a text that was cut (cutToLength).
const cutMark = "…"

// The longest each text field may be, in the same units as
// maxMessageLength. Together they stay far below it, so a long summary or
// title is cut, not the link lines at the end of the message. URLs are
// never cut: a cut URL is a broken link.
const (
	maxCompanyLength        = 200
	maxTitleLength          = 300
	maxLocationLength       = 200
	maxEmploymentTypeLength = 100
	maxSummaryLength        = 1000 // the scorer writes 1–2 lines, about 200
)

// partSeparator joins the parts of one line, e.g. "8.8 · Acme · Engineer".
const partSeparator = " · "

// hiddenTag marks a job the company took off its public board
// (jobs.is_listed = 0). It is still open; see docs/design.md.
const hiddenTag = "hidden job"

// formatAlert writes the message for one alert, as plain text (no
// parse_mode), so "<b>" or "*" in a job's text arrive as they are:
//
//	8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters
//	Amsterdam, Netherlands · full time · hidden job
//	GPU cluster infra role: InfiniBand + NCCL tuning, strong match.
//	tech 9 · role 9 · seniority 7 · location 10
//	http://gogetjob.example:8080/jobs/4812
//	Posting: https://jobs.example.com/4812
//
// An empty field leaves its part out; a line with no parts is left out.
// Each field is put on one line, so a newline in a job's title cannot add a
// line that looks like one of ours (e.g. a fake "Posting:" link). A text
// field longer than its max…Length is cut; the whole message is cut at
// maxMessageLength only if the URLs alone are huge.
func formatAlert(alert match.Alert) string {
	var lines []string

	// 1. Score, company, title: what to look at first.
	lines = append(lines, joinParts(
		fmt.Sprintf("%.1f", alert.Overall),
		toShortLine(alert.Company, maxCompanyLength),
		toShortLine(alert.Title, maxTitleLength),
	))

	// 2. Where and how: each part only when known.
	hidden := ""
	if alert.Hidden {
		hidden = hiddenTag
	}
	lines = append(lines, joinParts(
		toShortLine(alert.Location, maxLocationLength),
		toShortLine(toPlainWords(alert.EmploymentType), maxEmploymentTypeLength),
		hidden,
	))

	// 3. Why: the scorer's reason, then the four category scores.
	lines = append(lines, toShortLine(alert.Summary, maxSummaryLength))
	scores := alert.Scores
	lines = append(lines, joinParts(
		fmt.Sprintf("tech %d", scores.TechFit),
		fmt.Sprintf("role %d", scores.RoleFit),
		fmt.Sprintf("seniority %d", scores.SeniorityFit),
		fmt.Sprintf("location %d", scores.LocationFit),
	))

	// 4. Links: our page first, then the company's posting.
	lines = append(lines, toOneLine(alert.JobPageURL))
	if posting := toOneLine(alert.PostingURL); posting != "" {
		lines = append(lines, "Posting: "+posting)
	}

	return cutToLength(strings.Join(dropEmpty(lines), "\n"), maxMessageLength)
}

// joinParts joins the non-empty parts with partSeparator:
// ("Berlin", "", "hidden job") → "Berlin · hidden job".
func joinParts(parts ...string) string {
	return strings.Join(dropEmpty(parts), partSeparator)
}

// dropEmpty returns the strings that are not "".
func dropEmpty(texts []string) []string {
	var kept []string
	for _, text := range texts {
		if text != "" {
			kept = append(kept, text)
		}
	}
	return kept
}

// toOneLine puts text on one line: every run of spaces, tabs and newlines
// becomes one space, and the ends are trimmed. "Engineer\n Posting: x" →
// "Engineer Posting: x".
func toOneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// toPlainWords writes an ATS's employment type as lowercase words, so
// every board looks the same in the alert:
//
//	"FULL_TIME" → "full time"   (JSON-LD)
//	"FullTime"  → "full time"   (Ashby)
//	"Full-time" → "full time"   (Lever, SmartRecruiters)
//
// "_" and "-" become spaces, and so does the step from a lowercase to an
// uppercase letter.
func toPlainWords(text string) string {
	var words strings.Builder
	previous := ' '
	for _, r := range text {
		switch {
		case r == '_' || r == '-':
			r = ' '
		case unicode.IsUpper(r) && unicode.IsLower(previous):
			words.WriteRune(' ')
		}
		words.WriteRune(unicode.ToLower(r))
		previous = r
	}
	return words.String()
}

// toShortLine puts text on one line (toOneLine) and cuts it at maxLength
// (cutToLength).
func toShortLine(text string, maxLength int) string {
	return cutToLength(toOneLine(text), maxLength)
}

// cutToLength returns text unchanged when it is at most maxLength long
// (utf16Length). Otherwise it cuts it so that the kept part plus cutMark
// fits, and adds cutMark. It never splits a code point: 🚀 is kept or
// dropped whole (an emoji made of several code points may lose its tail).
func cutToLength(text string, maxLength int) string {
	if utf16Length(text) <= maxLength {
		return text
	}
	room := maxLength - utf16Length(cutMark)
	used := 0
	for i, r := range text {
		width := utf16.RuneLen(r)
		if used+width > room {
			return text[:i] + cutMark
		}
		used += width
	}
	return text // not reached: the text was longer than room
}

// utf16Length is the length of text the way Telegram counts it.
func utf16Length(text string) int {
	length := 0
	for _, r := range text {
		length += utf16.RuneLen(r)
	}
	return length
}
