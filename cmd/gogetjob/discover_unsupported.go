package main

// The companies whose jobs are in a system the tool has no client for (issue
// #104; rules: discover_unsupported_test.go). `gogetjob discover add` saves
// them, `gogetjob discover unsupported` counts and lists them. Of such a
// candidate, ATS is the job system and Slug the address of the jobs.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

// maxListedNameLength is how many characters of a name the list shows. A name
// is the title of a page, which can be a whole sentence.
const maxListedNameLength = 60

// runDiscoverUnsupported handles `gogetjob discover unsupported [system]`; args
// are the words after "unsupported". It sends no request and changes nothing.
func runDiscoverUnsupported(ctx context.Context, db *sql.DB, args []string, out io.Writer) error {
	if len(args) > 1 {
		return errors.New(discoverUsage)
	}
	unsupported, err := store.LoadUnsupportedCandidates(ctx, db)
	if err != nil {
		return fmt.Errorf("discover unsupported: %w", err)
	}
	if len(args) == 0 {
		return printSystemCounts(out, unsupported)
	}
	return printCompaniesOfSystem(out, unsupported, args[0])
}

// printSystemCounts prints one line per job system, most companies first, then
// by name.
func printSystemCounts(out io.Writer, unsupported []store.Candidate) error {
	companies := map[string]int{} // by system
	for _, candidate := range unsupported {
		companies[candidate.ATS]++
	}
	systems := slices.SortedFunc(maps.Keys(companies), func(a, b string) int {
		return cmp.Or(cmp.Compare(companies[b], companies[a]), cmp.Compare(a, b))
	})

	table := tabwriter.NewWriter(out, 0, 0, 5, ' ', 0)
	for _, system := range systems {
		fmt.Fprintf(table, "%s\t%d\n", system, companies[system])
	}
	return table.Flush()
}

// printCompaniesOfSystem prints the name, the website and the address of the
// jobs of each company of system, by name. A system without one is an error.
func printCompaniesOfSystem(out io.Writer, unsupported []store.Candidate, system string) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	isKnown := false
	for _, candidate := range unsupported {
		if strings.EqualFold(candidate.ATS, system) {
			isKnown = true
			fmt.Fprintf(table, "%s\t%s\t%s\n", util.Truncate(candidate.Name, maxListedNameLength), candidate.Website, candidate.Slug)
		}
	}
	if !isKnown {
		return fmt.Errorf("discover unsupported: no company of %q; without a system it shows all systems", system)
	}
	return table.Flush()
}

// saveUnsupportedWebsite saves a website without a board as an unsupported
// candidate, once, and prints what happened.
func saveUnsupportedWebsite(ctx context.Context, db *sql.DB, website string, found board.Resolution, out io.Writer) error {
	candidates, err := store.LoadCandidatesWithWebsite(ctx, db)
	if err != nil {
		return err
	}
	system, address := found.SystemName(), addressOfJobs(candidates, website, found)
	if saved, isSaved := findWebsite(candidates, website); isSaved {
		return updateSavedWebsite(ctx, db, saved, found, address, out)
	}

	answer, err := store.AddCandidate(ctx, db, store.NewCandidate{
		ATS:           system,
		Slug:          address,
		Name:          found.Name,
		Website:       website,
		Source:        "manual",
		IsUnsupported: true,
	}, time.Now())
	if err != nil {
		return err
	}
	whatHappened := "unsupported candidate added"
	if answer != store.NewlyInserted {
		whatHappened = string(answer)
	}
	printCandidate(out, whatHappened, system, address, found.Name)
	return nil
}

// updateSavedWebsite gives the candidate of a website that was added before the
// job system and the address of its jobs, when they say more than the saved
// ones: a page that cannot be read today takes nothing away. Only a row that is
// still unsupported changes.
func updateSavedWebsite(ctx context.Context, db *sql.DB, saved store.Candidate, found board.Resolution, address string, out io.Writer) error {
	system := found.SystemName()
	isOnJobSystem := board.IsSamePage(address, found.JobSystemPage)
	saysMore := isOnJobSystem || saved.ATS == board.CustomSystem && (system != board.CustomSystem || found.CareersPage != "")
	isSame := saved.ATS == system && saved.Slug == address

	if saysMore && !isSame {
		isUpdated, err := store.UpdateUnsupportedCandidate(ctx, db, saved.ID, system, address, store.CandidateUnsupported)
		if err != nil {
			return err
		}
		if isUpdated {
			printCandidate(out, "unsupported candidate changed", system, address, saved.Name)
			return nil
		}
	}
	printCandidate(out, string(store.AlreadyCandidate), saved.ATS, saved.Slug, saved.Name)
	return nil
}

// addressOfJobs returns the slug of an unsupported candidate: the page on the
// job system, else the careers page, else the website. A page on the job system
// that another company has already is a general one, and names none of the two.
// An address that is saved already comes back as it was written there.
func addressOfJobs(candidates []store.Candidate, website string, found board.Resolution) string {
	isOfAnotherCompany := slices.ContainsFunc(candidates, func(candidate store.Candidate) bool {
		return board.IsSamePage(candidate.Slug, found.JobSystemPage) && !board.IsSameHost(candidate.Website, website)
	})
	address := cmp.Or(found.JobSystemPage, found.CareersPage, website)
	if isOfAnotherCompany {
		address = cmp.Or(found.CareersPage, website)
	}

	for _, candidate := range candidates {
		if board.IsSamePage(candidate.Slug, address) {
			return candidate.Slug
		}
	}
	return address
}

// moveUnsupportedWebsite gives the unsupported candidate of website the board
// that was found by now, and the status new. isMoved is false when there is no
// such candidate, or when the board is a candidate or a company already.
func moveUnsupportedWebsite(ctx context.Context, db *sql.DB, website string, found board.Resolution) (saved store.Candidate, isMoved bool, err error) {
	candidates, err := store.LoadCandidatesWithWebsite(ctx, db)
	if err != nil {
		return store.Candidate{}, false, err
	}
	saved, isSaved := findWebsite(candidates, website)
	if !isSaved {
		return store.Candidate{}, false, nil
	}
	isMoved, err = store.UpdateUnsupportedCandidate(ctx, db, saved.ID, found.ATS, found.Slug, store.CandidateNew)
	return saved, isMoved, err
}

// findWebsite returns the candidate that was found through website, however its
// address was typed.
func findWebsite(candidates []store.Candidate, website string) (saved store.Candidate, isSaved bool) {
	for _, candidate := range candidates {
		if board.IsSamePage(candidate.Website, website) {
			return candidate, true
		}
	}
	return store.Candidate{}, false
}
