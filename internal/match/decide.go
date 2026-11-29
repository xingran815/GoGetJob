// Package match decides which jobs are worth scoring. The pre-filter
// (decide) drops jobs that clearly do not fit, using word lists, with no
// network and no cost; the stage applies it to every job in state 'new'.
package match

import (
	"slices"
	"strings"
	"unicode"
)

// PrefilterConfig holds the pre-filter's word lists, read from the private
// profile/prefilter.yaml (see the comments there for the rules).
// Words and phrases match whole words, ignoring case.
type PrefilterConfig struct {
	TypeDrop           []string `yaml:"type_drop"`            // employment types to drop
	TitleDeny          []string `yaml:"title_deny"`           // a match in the title drops the job
	LocationKeep       []string `yaml:"location_keep"`        // makes a location part good
	LocationRemoteOnly []string `yaml:"location_remote_only"` // makes a part bad unless it says "remote"
	LocationDeny       []string `yaml:"location_deny"`        // makes a part bad, whatever else it names
	LocationCodes      []string `yaml:"location_codes"`       // US state codes: weaker than keep words
}

// Job is what the pre-filter knows about one job. Empty means unknown.
type Job struct {
	ID             int64 // jobs.id; used by the stage, not by decide
	Title          string
	Location       string // as the ATS sends it, e.g. "Amsterdam, Netherlands; Remote - Europe"
	EmploymentType string // e.g. "FullTime", "Contract"; "" = unknown
}

// decide is the pre-filter for one job: keep it (worth an LLM call) or
// drop it, with a short reason such as "title: recruiter". It is pure:
// no DB, no network, same answer for the same input.
func decide(j Job, cfg PrefilterConfig) (keep bool, reason string) {
	// 1. Employment type: drop only types on the drop list. Contract is
	// never on it; an unknown type ("") matches nothing, so it is kept.
	for _, t := range cfg.TypeDrop {
		if strings.EqualFold(j.EmploymentType, t) {
			return false, "type: " + t
		}
	}

	// 2. Title: a deny phrase as whole words drops the job, even a contract
	// ("Recruiter, GTM (Contract)"). Whole words: "sales" is not in
	// "Salesforce", "manager" is not in "Management".
	titleWords := splitWords(j.Title)
	for _, w := range cfg.TitleDeny {
		if hasPhrase(titleWords, w) {
			return false, "title: " + w
		}
	}

	// 3. Location: judge each part on its own. One keep part keeps the
	// job; else the first drop part drops it; else (nothing known) keep.
	dropReason := ""
	for _, part := range locationParts(j.Location) {
		d, r := judgeLocPart(splitWords(part), cfg)
		if d == decisionKeep {
			return true, ""
		}
		if d == decisionDrop && dropReason == "" {
			dropReason = r
		}
	}
	if dropReason != "" {
		return false, "location: " + dropReason
	}
	return true, ""
}

// locDecision is the answer for one location part: keep, drop or unknown.
type locDecision int

const (
	decisionUnknown locDecision = iota // the part names no known place, e.g. "onsite"
	decisionKeep                       // a wanted place: keeps the whole job
	decisionDrop                       // an unwanted place: drops the job, unless another part says keep
)

// judgeLocPart judges the words of one location part, strongest rule
// first: deny › remote-only (without "remote") › keep › state code.
// reason is the word that matched for decisionDrop, and "" otherwise.
func judgeLocPart(ws []string, cfg PrefilterConfig) (decision locDecision, reason string) {
	for _, w := range cfg.LocationDeny {
		if hasPhrase(ws, w) {
			return decisionDrop, w
		}
	}
	if !hasPhrase(ws, "remote") {
		for _, w := range cfg.LocationRemoteOnly {
			if hasPhrase(ws, w) {
				return decisionDrop, w
			}
		}
	}
	for _, w := range cfg.LocationKeep {
		if hasPhrase(ws, w) {
			return decisionKeep, ""
		}
	}
	for _, w := range cfg.LocationCodes {
		if hasPhrase(ws, w) {
			return decisionDrop, w
		}
	}
	return decisionUnknown, ""
}

// splitWords lower-cases s and cuts it into words: every rune that is not a
// letter separates two words. "Remote - US (1)" → ["remote" "us"].
// "é" is a letter, so "Québec" stays one word.
func splitWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
}

// partSplitter turns every part separator into ";". " or " has spaces
// around it, so the "or" inside "Oregon" or "New York" is left alone.
var partSplitter = strings.NewReplacer("/", ";", " or ", ";")

// locationParts cuts a location into the parts that are judged one by one.
// It lower-cases first, so " OR " splits too.
// "Chicago, IL or Remote" → ["chicago, il" "remote"].
func locationParts(loc string) []string {
	return strings.Split(partSplitter.Replace(strings.ToLower(loc)), ";")
}

// hasPhrase reports whether the words of phrase appear next to each
// other, in order, in ws. So "us" is not found in ["russia"], and
// "united states" is found in ["remote" "united" "states"].
func hasPhrase(ws []string, phrase string) bool {
	p := splitWords(phrase)
	if len(p) == 0 {
		return false // an empty phrase matches nothing
	}
	// Slide a window of len(p) words along ws.
	for i := 0; i+len(p) <= len(ws); i++ {
		if slices.Equal(ws[i:i+len(p)], p) {
			return true
		}
	}
	return false
}
