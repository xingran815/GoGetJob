package main

// `gogetjob discover ...` finds job boards for the company list. So far it
// has one command, `import` (issue #98); the rules and their tests are in
// discover_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gogetjob/internal/board"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

const discoverUsage = `usage:
  gogetjob discover import <file>   load a list of job boards as candidates; sends no request
                                    (one board per line: <ats> <slug> [name ...], as in docs/boards.example.txt)`

// runDiscover handles `gogetjob discover ...`. args are the words after
// "discover". sources are the ATS clients, which check the form of a slug.
// What it prints goes to out (main: os.Stdout).
func runDiscover(ctx context.Context, db *sql.DB, sources map[string]source.Source, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(discoverUsage)
	}
	if args[0] != "import" {
		return fmt.Errorf("unknown discover command %q\n%s", args[0], discoverUsage)
	}
	if len(args) != 2 {
		return errors.New(discoverUsage)
	}
	summary, err := importBoards(ctx, db, sources, args[1], time.Now())
	if err != nil {
		return fmt.Errorf("discover import: %w", err)
	}
	summary.print(out)
	return nil
}

// importSummary says what became of the boards of one file.
type importSummary struct {
	Added        int      // new candidates
	Company      int      // in the company list already
	Candidate    int      // a candidate already, also by an earlier line of the file
	InvalidLines []string // `line 17: unknown ats "greenhous"`
}

// print writes the numbers in one line, then one line per invalid line.
func (summary importSummary) print(out io.Writer) {
	fmt.Fprintf(out, "discover import: added=%d company=%d candidate=%d invalid=%d\n",
		summary.Added, summary.Company, summary.Candidate, len(summary.InvalidLines))
	for _, invalidLine := range summary.InvalidLines {
		fmt.Fprintln(out, invalidLine)
	}
}

// importBoards adds the boards listed in the file at path as candidates
// found at now. An invalid line is only reported. A database error stops the
// import: the boards before it stay, and a second import adds the rest.
func importBoards(ctx context.Context, db *sql.DB, sources map[string]source.Source, path string, now time.Time) (importSummary, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return importSummary{}, err
	}
	text := strings.TrimPrefix(string(content), "\ufeff") // the byte order mark some Windows editors write

	var summary importSummary
	lineNumber := 0
	for line := range strings.Lines(text) {
		lineNumber++
		words := splitBoardLine(line)
		if len(words) == 0 {
			continue
		}
		if err := checkBoardWords(sources, words); err != nil {
			summary.InvalidLines = append(summary.InvalidLines, fmt.Sprintf("line %d: %v", lineNumber, err))
			continue
		}
		answer, err := store.AddCandidate(ctx, db, store.NewCandidate{
			ATS:    words[0],
			Slug:   words[1],
			Name:   strings.Join(words[2:], " "),
			Source: "file:" + filepath.Base(path),
		}, now)
		if err != nil {
			return importSummary{}, fmt.Errorf("line %d: %w", lineNumber, err)
		}
		switch answer {
		case store.NewlyInserted:
			summary.Added++
		case store.AlreadyCompany:
			summary.Company++
		case store.AlreadyCandidate:
			summary.Candidate++
		}
	}
	return summary, nil
}

// splitBoardLine returns the words of a line without its comment, which
// begins at a word that starts with "#". A "#" inside a word is part of it:
//
//	"jsonld https://jobs.example.com/all#/job/ Example  # by hand"
//	→ ["jsonld" "https://jobs.example.com/all#/job/" "Example"]
func splitBoardLine(line string) []string {
	words := strings.Fields(line)
	commentStart := slices.IndexFunc(words, func(word string) bool { return strings.HasPrefix(word, "#") })
	if commentStart >= 0 {
		return words[:commentStart]
	}
	return words
}

// checkBoardWords returns what is wrong with the words of one line:
// <ats> <slug> [name ...]. It sends no request.
func checkBoardWords(sources map[string]source.Source, words []string) error {
	if len(words) < 2 {
		return errors.New("the slug is missing, want <ats> <slug> [name ...]")
	}
	ats, slug := words[0], words[1]
	if !slices.Contains(store.KnownATS(), ats) {
		return fmt.Errorf("%w %q", store.ErrUnknownATS, ats)
	}
	return board.CheckSlug(sources, ats, slug)
}
