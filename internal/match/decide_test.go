package match

// Failing tests for issue #5: the pure decide function (no DB).
// You write decide, then connect it in adapter_test.go.
//
// Rules these tests check:
//   - Order: employment type, then title, then location. First drop wins.
//   - Employment type: drop only types on the drop list. Contract, FullTime
//     and an unknown (empty) type are kept. Contract only protects against
//     the type rule: a contract recruiter is still dropped by its title.
//   - Title and location words match whole words, case-insensitive:
//     "us" is not inside "russia", "sales" is not inside "salesforce".
//   - Location, split into parts at ";". A part is good when it names a
//     keep word and no deny word. One good part keeps the job
//     ("Remote - Europe; Remote - United States"). "Remote - United States"
//     is one part with both, so not good. No good part but a deny word
//     somewhere → dropped. Nothing matched → kept. A US job with a
//     separate "; Remote" part is kept (decided in #5: loose wins).
//   - Missing data never drops a job.
//   - A dropped job's reason starts with "type: ", "title: " or "location: ".
//
// Titles and locations are real values from the DB (see
// docs/queries/prefilter-words.sql), unless marked "made up".

import (
	"strings"
	"testing"
)

// decideCase is one table row: a job's fields and what decide must answer.
type decideCase struct {
	name           string
	title          string
	location       string
	offices        []string
	employmentType string

	wantKeep   bool
	wantReason string // when dropped: the prefix the reason must start with
}

// words are the word lists for every row below.
var words = testWords{
	TypeDrop:  []string{"Temporary Mission", "Intern", "Internship"},
	TitleDeny: []string{"recruiter", "recruiting", "account executive", "sales", "intern", "internship"},
	LocationKeep: []string{
		"netherlands", "amsterdam", "europe", "emea", "remote",
	},
	LocationDeny: []string{
		"united states", "usa", "us",
		"san francisco", "seattle",
		"ca", "co", "ny", "nj", "tx", "wa", "mo",
	},
}

const (
	keep        = true
	drop        = false
	byType      = "type: "
	byTitle     = "title: "
	byLocation  = "location: "
	gpuEngineer = "Senior Infrastructure Engineer, GPU Clusters" // made up, neutral title
)

func TestDecide(t *testing.T) {
	tests := []decideCase{
		// --- employment type ---
		{name: "contract kept", title: "AI Science Writer, Nebius Academy (Contract)",
			location: "Remote - Europe", employmentType: "Contract", wantKeep: keep},
		{name: "full time kept", title: gpuEngineer,
			location: "Amsterdam, Netherlands", employmentType: "FullTime", wantKeep: keep},
		{name: "unknown type kept", title: gpuEngineer,
			location: "Amsterdam, Netherlands", employmentType: "", wantKeep: keep},
		{name: "type on drop list", title: gpuEngineer,
			location: "Amsterdam, Netherlands", employmentType: "Temporary Mission",
			wantKeep: drop, wantReason: byType},
		// Interns are dropped (decided in #5): by type, or by title when the
		// type is unknown (most jobs have no employment type).
		{name: "intern type", title: "Marketing Operations Intern",
			location: "Remote - Europe", employmentType: "Intern", wantKeep: drop, wantReason: byType},
		{name: "internship type", title: "Administrative Customer Care Officer - Internship",
			location: "Remote - Europe", employmentType: "Internship", wantKeep: drop, wantReason: byType},
		{name: "type case does not matter", title: gpuEngineer,
			location: "Remote - Europe", employmentType: "intern", wantKeep: drop, wantReason: byType},

		// --- title ---
		{name: "recruiter", title: "Recruiter, Data Center Operations",
			location: "Amsterdam, Netherlands", wantKeep: drop, wantReason: byTitle},
		{name: "recruiting", title: "Early Careers Recruiting Coordinator",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "two-word phrase", title: "Enterprise Account Executive, AI Labs",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "title case does not matter", title: "Head of SALES",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "intern title, unknown type", title: "AI Applied Research PhD Intern, Summer 2027",
			location: "Amsterdam, Netherlands", wantKeep: drop, wantReason: byTitle},
		{name: "international is not intern", title: "Director of International Affairs",
			location: "Remote - Europe", wantKeep: keep},
		{name: "internal is not intern", title: "Head of Internal Audit",
			location: "Remote - Europe", wantKeep: keep},
		{name: "salesforce is not sales", title: "Salesforce Administrator",
			location: "Remote - Europe", wantKeep: keep},
		{name: "executive alone is not account executive", title: "Executive Assistant", // made up
			location: "Remote - Europe", wantKeep: keep},
		{name: "contract recruiter still dropped", title: "Recruiter, GTM (Contract)",
			location: "Remote - Europe", employmentType: "Contract", wantKeep: drop, wantReason: byTitle},
		{name: "title checked before location", title: "Head of Sales",
			location: "San Francisco, CA", wantKeep: drop, wantReason: byTitle},

		// --- location: kept ---
		{name: "empty location", title: gpuEngineer, location: "", wantKeep: keep},
		// How offices count is your call (open in #5); this row holds either way.
		{name: "empty location, good office", title: gpuEngineer, location: "",
			offices: []string{"Amsterdam, Netherlands"}, wantKeep: keep},
		{name: "plain remote", title: gpuEngineer, location: "Remote", wantKeep: keep},
		{name: "emea", title: gpuEngineer, location: "Remote - EMEA, UK", wantKeep: keep},
		{name: "amsterdam", title: gpuEngineer, location: "Amsterdam, Netherlands", wantKeep: keep},
		{name: "remote europe", title: gpuEngineer, location: "Remote - Europe", wantKeep: keep},
		{name: "mixed: one good part", title: gpuEngineer,
			location: "Austin, Texas, United States; Remote; Remote - Europe",
			wantKeep: keep},
		{name: "mixed: europe and us remote", title: gpuEngineer,
			location: "Remote - Europe; Remote - United States", wantKeep: keep},
		{name: "us job with a separate remote part", title: gpuEngineer,
			location: "Palo Alto, United States; Remote", wantKeep: keep},
		{name: "unknown place", title: gpuEngineer, location: "Pune or Bangalore, India", wantKeep: keep},
		{name: "us is not inside russia", title: gpuEngineer, location: "Moscow, Russia", wantKeep: keep}, // made up
		{name: "ca is not inside canada", title: gpuEngineer, location: "Quebec, Canada", wantKeep: keep},
		{name: "non-ascii letters", title: gpuEngineer,
			location: "Québec City, QC - Data Center, Canada; Onsite", wantKeep: keep},
		{name: "onsite suffix alone", title: gpuEngineer, location: "Seoul, South Korea; Hybrid", wantKeep: keep},

		// --- location: dropped ---
		{name: "remote - united states", title: gpuEngineer,
			location: "Remote - United States", wantKeep: drop, wantReason: byLocation},
		{name: "remote, united states", title: gpuEngineer,
			location: "Remote, United States", wantKeep: drop, wantReason: byLocation},
		{name: "remote - usa", title: gpuEngineer,
			location: "Remote - USA, United States", wantKeep: drop, wantReason: byLocation},
		{name: "san francisco, ca", title: gpuEngineer,
			location: "San Francisco, CA", wantKeep: drop, wantReason: byLocation},
		{name: "city only", title: gpuEngineer,
			location: "San Francisco", wantKeep: drop, wantReason: byLocation},
		{name: "us cities with slashes", title: gpuEngineer,
			location: "Livingston, NJ / New York, NY / Sunnyvale, CA / Bellevue, WA",
			wantKeep: drop, wantReason: byLocation},
		{name: "all parts us", title: gpuEngineer,
			location: "Warrenton, MO - US, United States; Remote - US, United States; Onsite",
			wantKeep: drop, wantReason: byLocation},
		{name: "location case does not matter", title: gpuEngineer,
			location: "SEATTLE", wantKeep: drop, wantReason: byLocation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keep, reason := callDecide(tt, words)
			if keep != tt.wantKeep {
				t.Fatalf("title %q, location %q, type %q: keep = %v (reason %q), want %v",
					tt.title, tt.location, tt.employmentType, keep, reason, tt.wantKeep)
			}
			if !keep && !strings.HasPrefix(reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to start with %q", reason, tt.wantReason)
			}
			if !keep && strings.TrimPrefix(reason, tt.wantReason) == "" {
				t.Errorf("reason = %q: say which word matched, e.g. %q", reason, tt.wantReason+"word")
			}
		})
	}
}
