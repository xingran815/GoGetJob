package match

// Failing tests for issue #5: the pure decide function (no DB).
// You write decide, then connect it in adapter_test.go.
//
// Rules these tests check:
//   - Order: employment type, then department, then title, then location.
//     First drop wins.
//   - Department: a DepartmentDrop word in any one of the job's department
//     names drops it. No departments is missing data: never a drop.
//   - Employment type: drop only types on the drop list. Contract, FullTime
//     and an unknown (empty) type are kept. Contract only protects against
//     the type rule: a contract recruiter is still dropped by its title.
//   - Title and location words match whole words, case-insensitive:
//     "us" is not inside "russia", "sales" is not inside "salesforce".
//   - Location is split into parts at ";", "/" and " or ". Inside one
//     part, strongest first:
//       1. a Location.Drop word        → drop part ("Remote - United States")
//       2. a Location.DropUnlessRemote word → drop part, unless the part also
//          says "remote" ("Remote - Freedonia" is a keep part)
//       3. a Location.Keep word        → keep part
//       4. a Location.USCodesDrop word → drop part; a keep word beats a code
//          ("Utrecht, UT, Netherlands" is keep, "Dallas, TX" is drop)
//       5. none of them                → unknown part ("Onsite")
//     One keep part keeps the job ("Remote - Europe; Remote - United
//     States"); else a drop part drops it; else the job is kept. A US job
//     with a separate "; Remote" part is kept (decided in #5: loose wins).
//   - Missing data never drops a job.
//   - A dropped job's reason starts with "employment_type: ", "department: ", "title: "
//     or "location: ".
//
// Titles and locations are real values from the DB (see
// docs/queries/prefilter-words.sql), unless marked "made up". The word
// lists are neutral test data; "Freedonia" is a made-up country.
// TestGolden_WordFilter (golden_test.go) checks the real, private lists.

import (
	"strings"
	"testing"
)

// decideCase is one table row: a job's fields and what decide must answer.
type decideCase struct {
	name           string
	title          string
	departments    []string
	location       string
	employmentType string

	wantKeep   bool
	wantReason string // when dropped: the prefix the reason must start with
}

// words are the word lists for every row below.
var words = testWords{
	EmploymentTypeDrop: []string{"Temporary Mission", "Intern", "Internship"},
	DepartmentDrop:     []string{"finance", "legal", "g&a", "supply chain"},
	TitleDrop: []string{
		"recruiter", "recruiting", "account executive", "sales", "intern", "internship",
		"manager", "technician", "principal", "director", "head of",
	},
	Location: testLocationWords{
		Keep:             []string{"netherlands", "amsterdam", "utrecht", "europe", "emea", "remote"},
		Drop:             []string{"united states", "usa", "us", "san francisco", "seattle"},
		DropUnlessRemote: []string{"freedonia"},
		USCodesDrop:      []string{"ca", "co", "il", "ny", "nj", "tx", "ut", "wa", "mo"},
	},
}

const (
	keep        = true
	drop        = false
	byType      = "employment_type: "
	byDept      = "department: "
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

		// --- department ---
		{name: "department on drop list", title: "Fixed Assets Lead", departments: []string{"Finance"},
			location: "Amsterdam, Netherlands", wantKeep: drop, wantReason: byDept},
		{name: "one of two departments is enough", title: "Compliance Due Diligence Specialist",
			departments: []string{"G&A", "Legal"},
			location:    "Amsterdam, Netherlands", wantKeep: drop, wantReason: byDept},
		{name: "second department matches", title: gpuEngineer, // made up
			departments: []string{"Data Center Business", "Supply Chain"},
			location:    "Remote - Europe", wantKeep: drop, wantReason: byDept},
		{name: "word inside a longer department name", title: "Data Analyst",
			departments: []string{"Accounting & Finance"},
			location:    "Remote - Europe", wantKeep: drop, wantReason: byDept},
		{name: "department with a symbol", title: gpuEngineer, departments: []string{"Data Center - G&A"},
			location: "Remote - Europe", wantKeep: drop, wantReason: byDept},
		{name: "department case does not matter", title: gpuEngineer, departments: []string{"LEGAL"}, // made up
			location: "Remote - Europe", wantKeep: drop, wantReason: byDept},
		{name: "financing is not finance", title: gpuEngineer, departments: []string{"Strategic Financing"},
			location: "Remote - Europe", wantKeep: keep},
		{name: "supply alone is not supply chain", title: gpuEngineer, departments: []string{"Supply"},
			location: "Remote - Europe", wantKeep: keep},
		{name: "engineering department kept", title: gpuEngineer, departments: []string{"Infrastructure", "SRE"},
			location: "Remote - Europe", wantKeep: keep},
		{name: "no departments kept", title: gpuEngineer, departments: nil,
			location: "Remote - Europe", wantKeep: keep},
		{name: "type checked before department", title: "Finance Intern", departments: []string{"Finance"}, // made up
			location: "Remote - Europe", employmentType: "Intern", wantKeep: drop, wantReason: byType},
		{name: "department checked before title", title: "Legal Recruiter", departments: []string{"Legal"}, // made up
			location: "San Francisco, CA", wantKeep: drop, wantReason: byDept},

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
		{name: "international is not intern", title: "International Network Engineer", // made up
			location: "Remote - Europe", wantKeep: keep},
		{name: "internal is not intern", title: "Staff Software Engineer, Internal Tools & Automation",
			location: "Remote - Europe", wantKeep: keep},
		{name: "engineering manager", title: "Engineering Manager, Software (AI Cloud)",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "program manager", title: "Senior Technical Program Manager - Public Cloud",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "management is not manager", title: "Senior Software Engineer (Capacity and Quota Management)",
			location: "Remote - Europe", wantKeep: keep},
		{name: "data center technician", title: "Data Center Technician",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "data center alone is kept", title: "Data Center Solutions Architect",
			location: "Remote - Europe", wantKeep: keep},
		{name: "principal", title: "Principal Software Engineer",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "director", title: "Director of Engineering", // made up
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "head of", title: "Head of Inference",
			location: "Remote - Europe", wantKeep: drop, wantReason: byTitle},
		{name: "staff is kept", title: "Staff Engineer, Distributed Storage & AI Infrastructure",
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
		{name: "plain remote", title: gpuEngineer, location: "Remote", wantKeep: keep},
		{name: "emea", title: gpuEngineer, location: "Remote - EMEA, UK", wantKeep: keep},
		{name: "amsterdam", title: gpuEngineer, location: "Amsterdam, Netherlands", wantKeep: keep},
		{name: "remote europe", title: gpuEngineer, location: "Remote - Europe", wantKeep: keep},
		{name: "mixed: one keep part", title: gpuEngineer,
			location: "Austin, Texas, United States; Remote; Remote - Europe",
			wantKeep: keep},
		{name: "mixed: europe and us remote", title: gpuEngineer,
			location: "Remote - Europe; Remote - United States", wantKeep: keep},
		{name: "us job with a separate remote part", title: gpuEngineer,
			location: "Palo Alto, United States; Remote", wantKeep: keep},
		{name: "or splits parts", title: "Senior Software Engineer, Compute Platform",
			location: "Chicago, IL or Remote", wantKeep: keep},
		{name: "slash splits parts", title: gpuEngineer,
			location: "Amsterdam, Netherlands / New York, NY", wantKeep: keep}, // made up
		{name: "keep word beats a state code", title: gpuEngineer,
			location: "Utrecht, UT, Netherlands", wantKeep: keep}, // made up
		{name: "remote-only place, remote", title: gpuEngineer,
			location: "Remote - Freedonia", wantKeep: keep}, // made up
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
		{name: "state code alone", title: gpuEngineer,
			location: "Dallas, TX", wantKeep: drop, wantReason: byLocation},
		{name: "remote-only place, on site", title: gpuEngineer,
			location: "Freedonia City, Freedonia", wantKeep: drop, wantReason: byLocation}, // made up
		{name: "drop word beats keep word in one part", title: gpuEngineer,
			location: "Amsterdam, United States", wantKeep: drop, wantReason: byLocation}, // made up
		{name: "location case does not matter", title: gpuEngineer,
			location: "SEATTLE", wantKeep: drop, wantReason: byLocation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotKeep, reason := callDecide(tt, words)
			if gotKeep != tt.wantKeep {
				t.Fatalf("title %q, departments %q, location %q, type %q: keep = %v (reason %q), want %v",
					tt.title, tt.departments, tt.location, tt.employmentType, gotKeep, reason, tt.wantKeep)
			}
			if !gotKeep && !strings.HasPrefix(reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to start with %q", reason, tt.wantReason)
			}
			if !gotKeep && strings.TrimPrefix(reason, tt.wantReason) == "" {
				t.Errorf("reason = %q: say which word matched, e.g. %q", reason, tt.wantReason+"word")
			}
		})
	}
}
