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
		len(loc.Keep)+len(loc.Drop)+len(loc.DropUnlessRemote)+len(loc.USCodesDrop) == 0
}

// LocationWords are the word lists for one location part
// (see judgeLocationPart for which list wins).
type LocationWords struct {
	Keep             []string `yaml:"keep"`               // keeps the part
	Drop             []string `yaml:"drop"`               // drops the part, whatever else it names
	DropUnlessRemote []string `yaml:"drop_unless_remote"` // drops the part, unless it also says "remote"
	USCodesDrop      []string `yaml:"us_codes_drop"`      // US state codes: drop the part, but weaker than Keep
}

// PrefilterJob is what the pre-filter knows about one job. Empty means unknown.
type PrefilterJob struct {
	ID             int64 // jobs.id; used by the stage, not by decide
	Title          string
	Departments    []string // as the ATS sends them, e.g. ["G&A", "Legal"]; may be empty
	Location       string   // as the ATS sends it, e.g. "Amsterdam, Netherlands; Remote - Europe"
	EmploymentType string   // e.g. "FullTime", "Contract"; "" = unknown
}

// decision is the answer of a rule: keep, drop, or unknown when the rule
// has nothing to say.
type decision int

const (
	decisionUnknown decision = iota // nothing matched, e.g. the location part "onsite"
	decisionKeep                    // worth an LLM call
	decisionDrop                    // clearly not a fit
)

// decide is the pre-filter for one job: decisionKeep (worth an LLM call)
// or decisionDrop with a short reason such as "title: recruiter". It never
// returns decisionUnknown: a job that no rule drops is kept. It is pure:
// no DB, no network, same answer for the same input.
func decide(job PrefilterJob, cfg PrefilterConfig) (result decision, reason string) {
	// 1. Employment type: drop only types on the drop list. Contract is
	// never on it; an unknown type ("") matches nothing, so it is kept.
	for _, dropType := range cfg.EmploymentTypeDrop {
		if strings.EqualFold(job.EmploymentType, dropType) {
			return decisionDrop, "employment_type: " + dropType
		}
	}

	// 2. Department: a drop phrase as whole words in any one of the job's
	// departments drops it. Department names say more clearly than titles
	// what the team does ("Finance"), so they are checked first.
	for _, department := range job.Departments {
		departmentWords := splitWords(department)
		for _, dropWord := range cfg.DepartmentDrop {
			if hasPhrase(departmentWords, dropWord) {
				return decisionDrop, "department: " + dropWord
			}
		}
	}

	// 3. Title: a drop phrase as whole words drops the job, even a contract
	// ("Recruiter, GTM (Contract)"). Whole words: "sales" is not in
	// "Salesforce", "manager" is not in "Management".
	titleWords := splitWords(job.Title)
	for _, dropWord := range cfg.TitleDrop {
		if hasPhrase(titleWords, dropWord) {
			return decisionDrop, "title: " + dropWord
		}
	}

	// 4. Location: judge each part on its own. One keep part keeps the
	// job; else the first drop part drops it; else (nothing known) keep.
	firstDropWord := ""
	for _, part := range splitLocationParts(job.Location) {
		partDecision, partDropWord := judgeLocationPart(splitWords(part), cfg.Location)
		if partDecision == decisionKeep {
			return decisionKeep, ""
		}
		if partDecision == decisionDrop && firstDropWord == "" {
			firstDropWord = partDropWord
		}
	}
	if firstDropWord != "" {
		return decisionDrop, "location: " + firstDropWord
	}
	return decisionKeep, ""
}

// judgeLocationPart judges the words of one location part, strongest list
// first: Drop › DropUnlessRemote › Keep › USCodesDrop.
// dropWord is the word that matched for decisionDrop, and "" otherwise.
func judgeLocationPart(partWords []string, lists LocationWords) (result decision, dropWord string) {
	for _, word := range lists.Drop {
		if hasPhrase(partWords, word) {
			return decisionDrop, word
		}
	}
	if !hasPhrase(partWords, "remote") {
		for _, word := range lists.DropUnlessRemote {
			if hasPhrase(partWords, word) {
				return decisionDrop, word
			}
		}
	}
	for _, word := range lists.Keep {
		if hasPhrase(partWords, word) {
			return decisionKeep, ""
		}
	}
	for _, word := range lists.USCodesDrop {
		if hasPhrase(partWords, word) {
			return decisionDrop, word
		}
	}
	return decisionUnknown, ""
}

// splitWords lower-cases text and cuts it into words: every rune that is
// not a letter separates two words. "Remote - US (1)" → ["remote" "us"].
// "é" is a letter, so "Québec" stays one word.
func splitWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
}

// locationPartSeparators turns every part separator into ";". " or " has
// spaces around it, so the "or" inside "Oregon" or "New York" is left alone.
var locationPartSeparators = strings.NewReplacer("/", ";", " or ", ";")

// splitLocationParts cuts a location into the parts that are judged one
// by one. It lower-cases first, so " OR " splits too.
// "Chicago, IL or Remote" → ["chicago, il" "remote"].
func splitLocationParts(location string) []string {
	return strings.Split(locationPartSeparators.Replace(strings.ToLower(location)), ";")
}

// hasPhrase reports whether the words of phrase appear next to each
// other, in order, in words. So "us" is not found in ["russia"], and
// "united states" is found in ["remote" "united" "states"].
func hasPhrase(words []string, phrase string) bool {
	phraseWords := splitWords(phrase)
	if len(phraseWords) == 0 {
		return false // an empty phrase matches nothing
	}
	// Slide a window of len(phraseWords) words along words.
	for start := 0; start+len(phraseWords) <= len(words); start++ {
		if slices.Equal(words[start:start+len(phraseWords)], phraseWords) {
			return true
		}
	}
	return false
}
