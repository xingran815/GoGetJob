package main

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/store"
)

// Rules for the companies whose job system has no client (#104):
//   - `discover add` saves a website without a board as unsupported: the job
//     system, or "custom", and the address of the jobs;
//   - the same website is saved once. A second add can only say more about
//     where the jobs are, or turn the row into the board that was found;
//   - `discover unsupported` counts them per system, most companies first;
//     with a system it lists its companies by name.

const (
	exampleWebsite = "https://www.example.com/"
	exampleJobs    = "https://jobs.example-ats.test/example-co"
)

// listCandidates returns all candidates in the order they were added, each as
// "status ats slug|name|website|source".
func listCandidates(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT status, ats, slug, COALESCE(name, 'NULL'), COALESCE(website, 'NULL'), source FROM candidates ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var list strings.Builder
	for rows.Next() {
		var status, ats, slug, name, website, source string
		if err := rows.Scan(&status, &ats, &slug, &name, &website, &source); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&list, "%s %s %s|%s|%s|%s\n", status, ats, slug, name, website, source)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return list.String()
}

// addWithoutBoard runs `discover add` for a website on which no board is.
func addWithoutBoard(t *testing.T, db *sql.DB, website string, pages websiteTransport) (printed string) {
	t.Helper()
	printed, err := runAdd(db, website, pages)
	if !errors.Is(err, errNoBoardFound) {
		t.Fatalf("add %s: %v, want errNoBoardFound", website, err)
	}
	return printed
}

func TestDiscoverAdd_AWebsiteWithoutABoardIsSavedAsUnsupported(t *testing.T) {
	const careersPage = exampleWebsite + "careers"
	tests := []struct {
		name  string
		pages websiteTransport
		want  string
	}{
		{"the careers page links to a job system", websiteTransport{
			exampleWebsite: `<title>ExampleCo</title><a href="/careers">Careers</a>`, careersPage: `<a href="` + exampleJobs + `">Jobs</a>`},
			"unsupported example-ats.test " + exampleJobs + "|ExampleCo|" + exampleWebsite + "|manual\n"},
		{"the job system is named without the page of the company", websiteTransport{
			exampleWebsite: `<a href="/careers">Careers</a>`, careersPage: `<a href="https://www.example-ats.test/">Job portal</a> <a href="https://example-ats.test/">Jobs</a>`},
			"unsupported example-ats.test " + careersPage + "|example.com|" + exampleWebsite + "|manual\n"},
		{"the jobs are on the own site", websiteTransport{exampleWebsite: `<a href="/careers">Careers</a>`, careersPage: "We hire."},
			"unsupported custom " + careersPage + "|example.com|" + exampleWebsite + "|manual\n"},
		{"nothing points anywhere", websiteTransport{exampleWebsite: "Hello"},
			"unsupported custom " + exampleWebsite + "|example.com|" + exampleWebsite + "|manual\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			printed := addWithoutBoard(t, db, exampleWebsite, tt.pages)
			if got := listCandidates(t, db); got != tt.want {
				t.Errorf("candidates = %q\n want %q", got, tt.want)
			}
			if !strings.Contains(printed, "\nunsupported candidate added: ") {
				t.Errorf("printed %q, want a line about the saved candidate", printed)
			}
		})
	}
}

func TestDiscoverAdd_AWebsiteThatCannotBeReadIsNotSaved(t *testing.T) {
	db := newTestDB(t)
	if _, err := runAdd(db, exampleWebsite, nil); err == nil || errors.Is(err, errNoBoardFound) {
		t.Errorf("err = %v, want the status 404", err)
	}
	if got := listCandidates(t, db); got != "" {
		t.Errorf("candidates = %q, want none", got)
	}
}

func TestDiscoverAdd_AWebsiteWithoutABoardIsSavedOnce(t *testing.T) {
	custom := "unsupported custom " + exampleWebsite + "|example.com|" + exampleWebsite + "|manual\n"
	withSystem := "unsupported example-ats.test " + exampleJobs + "|example.com|" + exampleWebsite + "|manual\n"
	jobsLink := `<a href="` + exampleJobs + `">Jobs</a>`
	tests := []struct {
		name, firstPage     string
		secondAdd           string // "" = exampleWebsite
		secondPage          string
		wantPrinted, wanted string
	}{
		{"nothing changed", jobsLink, "", jobsLink, "already a candidate: example-ats.test " + exampleJobs + " (example.com)\n", withSystem},
		{"typed in another way", "", "https://example.com", "", "already a candidate: custom " + exampleWebsite + " (example.com)\n", custom},
		{"now it names a job system", "", "", jobsLink, "unsupported candidate changed: example-ats.test " + exampleJobs + " (example.com)\n", withSystem},
		{"now it names another page of the job system", jobsLink, "", `<a href="` + exampleJobs + `-group">Jobs</a>`, "unsupported candidate changed: example-ats.test " + exampleJobs + "-group (example.com)\n",
			"unsupported example-ats.test " + exampleJobs + "-group|example.com|" + exampleWebsite + "|manual\n"},
		{"now it names only the home page of a job system", jobsLink, "", `<a href="https://www.other-ats.test/">Jobs</a>`, "already a candidate: example-ats.test " + exampleJobs + " (example.com)\n", withSystem},
		{"now it names a job system, but not the page of the company", "", "", `<a href="https://www.example-ats.test/">Jobs</a>`, "unsupported candidate changed: example-ats.test " + exampleWebsite + " (example.com)\n",
			"unsupported example-ats.test " + exampleWebsite + "|example.com|" + exampleWebsite + "|manual\n"},
		{"now it has a careers page", "", "", `<a href="/careers">Careers</a>`, "unsupported candidate changed: custom " + exampleWebsite + "careers (example.com)\n",
			"unsupported custom " + exampleWebsite + "careers|example.com|" + exampleWebsite + "|manual\n"},
		{"now it has only a careers page", jobsLink, "", `<a href="/careers">Careers</a>`, "already a candidate: example-ats.test " + exampleJobs + " (example.com)\n", withSystem},
		{"now it names none", jobsLink, "", "", "already a candidate: example-ats.test " + exampleJobs + " (example.com)\n", withSystem},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			addWithoutBoard(t, db, exampleWebsite, websiteTransport{exampleWebsite: tt.firstPage})
			second := tt.secondAdd
			if second == "" {
				second = exampleWebsite
			}

			printed := addWithoutBoard(t, db, second, websiteTransport{second: tt.secondPage})

			if !strings.HasSuffix(printed, tt.wantPrinted) {
				t.Errorf("printed %q, want at its end %q", printed, tt.wantPrinted)
			}
			if got := listCandidates(t, db); got != tt.wanted {
				t.Errorf("candidates = %q\n want %q", got, tt.wanted)
			}
		})
	}

	t.Run("a website that had a board keeps its row", func(t *testing.T) {
		db := newTestDB(t)
		if _, err := runAdd(db, exampleWebsite, websiteTransport{exampleWebsite: `<a href="https://jobs.lever.co/example-co">Jobs</a>`}); err != nil {
			t.Fatal(err)
		}
		before := listCandidates(t, db)
		printed := addWithoutBoard(t, db, exampleWebsite, websiteTransport{exampleWebsite: jobsLink})
		if after := listCandidates(t, db); after != before || !strings.HasSuffix(printed, "already a candidate: lever example-co (example.com)\n") {
			t.Errorf("printed %q; candidates = %q, want %q", printed, after, before)
		}
	})
	t.Run("two companies with one link to the job system are two candidates", func(t *testing.T) {
		db := newTestDB(t)
		for _, add := range []struct{ website, jobsPage string }{
			{exampleWebsite, "https://example-ats.test/jobs"},
			{"https://www.example.org/", "https://example-ats.test/jobs/"},
		} {
			addWithoutBoard(t, db, add.website, websiteTransport{add.website: `<a href="` + add.jobsPage + `">Jobs</a><a href="/careers">Careers</a>`})
		}
		want := "unsupported example-ats.test https://example-ats.test/jobs|example.com|" + exampleWebsite + "|manual\n" +
			"unsupported example-ats.test https://www.example.org/careers|example.org|https://www.example.org/|manual\n"
		if got := listCandidates(t, db); got != want {
			t.Errorf("candidates = %q\n want %q", got, want)
		}
	})
	t.Run("two pages of one website with one job system page are one candidate", func(t *testing.T) {
		db := newTestDB(t)
		var printed string
		for _, add := range []struct{ website, jobsPage string }{
			{exampleWebsite, exampleJobs},
			{exampleWebsite + "about", exampleJobs + "/"},
		} {
			printed = addWithoutBoard(t, db, add.website, websiteTransport{add.website: `<a href="` + add.jobsPage + `">Jobs</a>`})
		}
		if got := listCandidates(t, db); got != withSystem || !strings.Contains(printed, "\nalready a candidate: ") {
			t.Errorf("printed %q; candidates = %q\n want %q", printed, got, withSystem)
		}
	})
}

func TestDiscoverAdd_ABoardFoundLaterTakesTheUnsupportedRow(t *testing.T) {
	boardLink := websiteTransport{exampleWebsite: `<title>ExampleCo</title><a href="https://jobs.lever.co/example-co">Jobs</a>`}
	db := newTestDB(t)
	addWithoutBoard(t, db, exampleWebsite, websiteTransport{exampleWebsite: ""})

	printed, err := runAdd(db, exampleWebsite, boardLink)

	if err != nil || printed != "candidate added: lever example-co (example.com)\n" {
		t.Errorf("printed %q, %v", printed, err)
	}
	if got, want := listCandidates(t, db), "new lever example-co|example.com|"+exampleWebsite+"|manual\n"; got != want {
		t.Errorf("candidates = %q\n want %q", got, want)
	}

	t.Run("not when the board is a company", func(t *testing.T) {
		db := newTestDB(t)
		addWithoutBoard(t, db, exampleWebsite, websiteTransport{exampleWebsite: ""})
		if _, err := store.AddCompany(t.Context(), db, "Example Co", "lever", "example-co"); err != nil {
			t.Fatal(err)
		}
		before := listCandidates(t, db)
		printed, err := runAdd(db, exampleWebsite, boardLink)
		if err != nil || printed != "already a company: lever example-co (ExampleCo)\n" || listCandidates(t, db) != before {
			t.Errorf("printed %q, %v; candidates = %q, want %q", printed, err, listCandidates(t, db), before)
		}
	})
}

func TestDiscoverUnsupported(t *testing.T) {
	db := newTestDB(t)
	addUnsupported := func(system, name string) {
		t.Helper()
		website := "https://" + strings.ToLower(name) + ".example.com/"
		if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: system, Slug: website + "jobs", Name: name, Website: website, Source: "manual", IsUnsupported: true}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (printed string, err error) {
		var out bytes.Buffer
		err = runDiscover(t.Context(), db, nil, append([]string{"unsupported"}, args...), &out)
		return out.String(), err
	}
	if printed, err := run(); printed != "" || err != nil {
		t.Errorf("without a candidate: %q, %v; want nothing", printed, err)
	}

	// Not in the order of the output. "a-" and "custom" have one company each.
	addUnsupported("custom", "Delta")
	for _, name := range []string{"Beta", "alpha", "Gamma" + strings.Repeat("g", 100)} {
		addUnsupported("example-ats.test", name)
	}
	addUnsupported("a-longer-name.example.co.uk", "Epsilon")
	if _, err := store.AddCandidate(t.Context(), db, store.NewCandidate{ATS: "lever", Slug: "example-co", Source: "manual"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	longName := "Gamma" + strings.Repeat("g", 55)
	longHost := "https://gamma" + strings.Repeat("g", 100) + ".example.com/"

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"the count: most companies first, then by name", nil,
			"example-ats.test                3\n" +
				"a-longer-name.example.co.uk     1\n" +
				"custom                          1\n"},
		{"one system: its companies by name", []string{"Example-ATS.test"},
			fmt.Sprintf("%-62s%-*s%s\n", "alpha", len(longHost)+2, "https://alpha.example.com/", "https://alpha.example.com/jobs") +
				fmt.Sprintf("%-62s%-*s%s\n", "Beta", len(longHost)+2, "https://beta.example.com/", "https://beta.example.com/jobs") +
				fmt.Sprintf("%-62s%s  %sjobs\n", longName, longHost, longHost)},
		{"custom", []string{"custom"}, "Delta  https://delta.example.com/  https://delta.example.com/jobs\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if printed, err := run(tt.args...); err != nil || printed != tt.want {
				t.Errorf("printed, %v:\n%s want:\n%s", err, printed, tt.want)
			}
		})
	}

	for _, tt := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"lever"}, `no company of "lever"`}, // it has a client
		{[]string{"custom", "example-ats.test"}, "usage:"},
	} {
		if printed, err := run(tt.args...); printed != "" || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%q: printed %q, %v; want only an error with %q", tt.args, printed, err, tt.wantErr)
		}
	}
}
