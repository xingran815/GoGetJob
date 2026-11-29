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
	EmploymentTypeDrop []string      `yaml:"employment_type_drop"` // employment types to drop
	DepartmentDrop     []string      `yaml:"department_drop"`      // a match in a department name drops the job
	TitleDrop          []string      `yaml:"title_drop"`           // a match in the title drops the job
	Location           LocationWords `yaml:"location"`
}

// IsEmpty reports whether every word list is empty. With such a config
// decide keeps every job, so the caller should not run the pre-filter.
func (cfg PrefilterConfig) IsEmpty() bool {
	loc := cfg.Location
	return len(cfg.EmploymentTypeDrop)+len(cfg.DepartmentDrop)+len(cfg.TitleDrop)+
		len(loc.Keep)+len(loc.Drop)+len(loc.RemoteKeep)+len(loc.USCodesDrop) == 0
}

// LocationWords are the word lists for one location part
// (see judgeLocPart for which list wins).
type LocationWords struct {
	Keep        []string `yaml:"keep"`          // keeps the part
	Drop        []string `yaml:"drop"`          // drops the part, whatever else it names
	RemoteKeep  []string `yaml:"remote_keep"`   // keeps the part only when it also says "remote"
	USCodesDrop []string `yaml:"us_codes_drop"` // US state codes: drop the part, but weaker than Keep
}

// Job is what the pre-filter knows about one job. Empty means unknown.
type Job struct {
	ID             int64 // jobs.id; used by the stage, not by decide
	Title          string
	Departments    []string // as the ATS sends them, e.g. ["G&A", "Legal"]; may be empty
	Location       string   // as the ATS sends it, e.g. "Amsterdam, Netherlands; Remote - Europe"
	EmploymentType string   // e.g. "FullTime", "Contract"; "" = unknown
}

// decide is the pre-filter for one job: keep it (worth an LLM call) or
// drop it, with a short reason such as "title: recruiter". It is pure:
// no DB, no network, same answer for the same input.
func decide(j Job, cfg PrefilterConfig) (keep bool, reason string) {
	// 1. Employment type: drop only types on the drop list. Contract is
	// never on it; an unknown type ("") matches nothing, so it is kept.
	for _, t := range cfg.EmploymentTypeDrop {
		if strings.EqualFold(j.EmploymentType, t) {
			return false, "type: " + t
		}
	}

	// 2. Department: a drop phrase as whole words in any one of the job's
	// departments drops it. Department names say more clearly than titles
	// what the team does ("Finance"), so they are checked first.
	for _, dep := range j.Departments {
		depWords := splitWords(dep)
		for _, w := range cfg.DepartmentDrop {
			if hasPhrase(depWords, w) {
				return false, "department: " + w
			}
		}
	}

	// 3. Title: a drop phrase as whole words drops the job, even a contract
	// ("Recruiter, GTM (Contract)"). Whole words: "sales" is not in
	// "Salesforce", "manager" is not in "Management".
	titleWords := splitWords(j.Title)
	for _, w := range cfg.TitleDrop {
		if hasPhrase(titleWords, w) {
			return false, "title: " + w
		}
	}

	// 4. Location: judge each part on its own. One keep part keeps the
	// job; else the first drop part drops it; else (nothing known) keep.
	dropReason := ""
	for _, part := range locationParts(j.Location) {
		d, r := judgeLocPart(splitWords(part), cfg.Location)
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

// judgeLocPart judges the words of one location part, strongest list
// first: Drop › RemoteKeep (without "remote") › Keep › USCodesDrop.
// reason is the word that matched for decisionDrop, and "" otherwise.
func judgeLocPart(ws []string, loc LocationWords) (decision locDecision, reason string) {
	for _, w := range loc.Drop {
		if hasPhrase(ws, w) {
			return decisionDrop, w
		}
	}
	if !hasPhrase(ws, "remote") {
		for _, w := range loc.RemoteKeep {
			if hasPhrase(ws, w) {
				return decisionDrop, w
			}
		}
	}
	for _, w := range loc.Keep {
		if hasPhrase(ws, w) {
			return decisionKeep, ""
		}
	}
	for _, w := range loc.USCodesDrop {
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
