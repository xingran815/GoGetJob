package main

// `gogetjob discover add <url>` finds the job board of a company from its
// website and adds it as a candidate (issue #103; rules: discover_add_test.go).
// A website without a board is saved too (#104; discover_unsupported.go).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
	"gogetjob/internal/util"
)

// maxWebsiteLineLength is how many characters of a text that a website wrote
// are printed.
const maxWebsiteLineLength = 500

// errNoBoardFound is the end of a `discover add` that found no board. What
// there is to say is printed already.
var errNoBoardFound = errors.New("no board found")

// runDiscoverAdd handles `gogetjob discover add <url>`; args are the words
// after "add". It sends real requests to the website, never more than
// discover.resolve_max_requests.
func runDiscoverAdd(db *sql.DB, configPath string, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New(discoverUsage)
	}
	resolver, err := loadResolver(configPath)
	if err != nil {
		return err
	}
	return addBoardOfWebsite(db, resolver, args[0], out)
}

// addBoardOfWebsite looks for the board of website with resolver and adds it as
// a candidate; the next discovery run vets it. Without a board it prints the
// job system the website points to, saves the website as an unsupported
// candidate and returns errNoBoardFound.
func addBoardOfWebsite(db *sql.DB, resolver board.Resolver, website string, out io.Writer) error {
	if util.OneLine(website, len(website)) != website {
		return errors.New("discover add: the address has a hidden character, type it by hand") // it would be stored and printed
	}
	ctx := context.Background()
	found, err := resolver.Resolve(ctx, website)
	if err != nil {
		return fmt.Errorf("discover add: %s", util.OneLine(err.Error(), maxWebsiteLineLength)) // a redirect is text of the site
	}
	if found.ATS == "" {
		fmt.Fprintf(out, "no board found for %s\n", website)
		if found.JobSystem != "" {
			fmt.Fprintf(out, "job system: %s\n", util.OneLine(found.JobSystem, maxWebsiteLineLength))
		}
		for _, unread := range found.UnreadPages {
			fmt.Fprintf(out, "not read: %s\n", util.OneLine(unread.Error(), maxWebsiteLineLength))
		}
		if err := saveUnsupportedWebsite(ctx, db, website, found, out); err != nil {
			return fmt.Errorf("discover add: %w", err)
		}
		return errNoBoardFound
	}

	saved, isMoved, err := moveUnsupportedWebsite(ctx, db, website, found)
	if err != nil {
		return fmt.Errorf("discover add: %w", err)
	}
	if isMoved {
		printCandidate(out, "candidate added", found.ATS, found.Slug, saved.Name)
		return nil
	}
	answer, err := store.AddCandidate(ctx, db, store.NewCandidate{
		ATS:     found.ATS,
		Slug:    found.Slug,
		Name:    found.Name,
		Website: website,
		Source:  "manual",
	}, time.Now())
	if err != nil {
		return fmt.Errorf("discover add: %w", err)
	}
	whatHappened := "candidate added"
	if answer != store.NewlyInserted {
		whatHappened = string(answer) // "already a company"
	}
	printCandidate(out, whatHappened, found.ATS, found.Slug, found.Name)
	return nil
}

// printCandidate prints `candidate added: ashby exampleco (ExampleCo)`.
func printCandidate(out io.Writer, whatHappened, ats, slug, name string) {
	fmt.Fprintf(out, "%s: %s %s", whatHappened, ats, slug)
	if name != "" {
		fmt.Fprintf(out, " (%s)", name)
	}
	fmt.Fprintln(out)
}

// loadResolver builds the Resolver from the config file: its limit and the
// pause of a discovery run (block `discover`), and the body limit of the poll.
func loadResolver(configPath string) (board.Resolver, error) {
	fc, err := readFileConfig(configPath)
	if err != nil {
		return board.Resolver{}, err
	}
	limits, err := fc.discoverLimits(configPath)
	if err != nil {
		return board.Resolver{}, err
	}
	_, maxBodyBytes, err := loadPollConfig(configPath)
	if err != nil {
		return board.Resolver{}, err
	}
	maxRequests := board.DefaultResolveMaxRequests
	if fc.Discover.ResolveMaxRequests != nil {
		maxRequests = *fc.Discover.ResolveMaxRequests
	}
	if maxRequests <= 0 {
		return board.Resolver{}, fmt.Errorf("config %s: discover.resolve_max_requests: must be greater than 0, got %d", configPath, maxRequests)
	}
	return board.Resolver{
		Sources:     initSources(nil, 0, nil, source.JSONLDConfig{}), // they only check the slug
		Pages:       source.NewPageReader(nil, maxBodyBytes),
		Pacer:       source.NewSlowRequestPacer(limits.RequestDelay, limits.RequestJitter, nil),
		MaxRequests: maxRequests,
	}, nil
}
