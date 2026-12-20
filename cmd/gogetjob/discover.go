package main

// `gogetjob discover ...` finds job boards for the company list: `import`
// loads a list of them as candidates (issue #98; rules: discover_test.go), `add`
// finds the board of one website (#103; discover_add.go), `unsupported` counts
// the job systems without a client (#104; discover_unsupported.go), and
// without a further word it vets the candidates that wait (#100; rules:
// internal/discover/run_test.go), adds approved ones to the company list
// (#101; rules: internal/discover/add_test.go) and tells the owner in Telegram
// (#102; rules: internal/discover/messages_test.go).

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"gogetjob/internal/board"
	"gogetjob/internal/discover"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
	"gogetjob/internal/telegram"
)

// maxBoardFieldLength is the limit of a slug and of a name, in characters, as
// in the form of the web UI.
const maxBoardFieldLength = 500

const discoverUsage = `usage:
  gogetjob discover                 vet the candidates that wait: read each board once, slowly;
                                    then add approved ones to the company list, a few per day,
                                    and ask in Telegram about boards with few passes
  gogetjob discover -no-add         the same, but add nothing
  gogetjob discover add <url>       find the job board of a company from its website (https) and
                                    add it as a candidate; reads a few pages of the website
  gogetjob discover unsupported     count the companies per job system the tool has no client for
  gogetjob discover unsupported <system>
                                    list the companies of one of these systems
  gogetjob discover import <file>   load a list of job boards as candidates; sends no request
                                    (one board per line: <ats> <slug> [name ...], as in docs/boards.example.txt)`

// parseDiscoverFlags reads the flags of a discovery run, the words after
// `discover`. Another word beside them is an error.
func parseDiscoverFlags(args []string) (noAdd bool, err error) {
	discoverFlags := flag.NewFlagSet("discover", flag.ContinueOnError)
	discoverFlags.BoolVar(&noAdd, "no-add", false, "add no approved board to the company list")
	if err := discoverFlags.Parse(args); err != nil {
		return false, err
	}
	if discoverFlags.NArg() > 0 {
		return false, fmt.Errorf("discover: unexpected argument %q\n%s", discoverFlags.Arg(0), discoverUsage)
	}
	return noAdd, nil
}

// runDiscoverVets handles `gogetjob discover`: one run over the candidates that
// are due, which then adds approved boards, unless noAdd. It prints the summary
// line to out, also when the run ends early.
// Ctrl-C and SIGTERM end it at once, but for a message on its way, and are no
// error; a second signal kills the process. Without the two Telegram variables it sends no message; with one of
// them it does not start, as poll.
func runDiscoverVets(db *sql.DB, configPath, prefilterPath string, noAdd bool, out io.Writer) error {
	cfg, err := loadDiscoverConfig(configPath, prefilterPath)
	if err != nil {
		return err
	}
	cfg.NoAdd = noAdd
	sender, err := telegram.NewSenderFromEnv(nil)
	if err != nil && !errors.Is(err, telegram.ErrNotConfigured) {
		return fmt.Errorf("discover: %w", err)
	}
	if sender != nil { // else Messenger stays a plain nil, which the run checks for
		cfg.Messenger = sender
	}
	_, maxBodyBytes, err := loadPollConfig(configPath)
	if err != nil {
		return err
	}
	cfg.Vet.Sources, err = initPollSourcesFromConfig(configPath, maxBodyBytes, prefilterPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, the next one kills again

	summary, err := discover.Run(ctx, db, cfg, time.Now())
	if ctx.Err() != nil {
		log.Print("discover: stopped by a signal; the boards left are vetted or added in a later run")
	}
	fmt.Fprintln(out, summary)
	return err
}

// runDiscover handles `gogetjob discover ...` with a further word. args are the
// words after "discover". sources are the ATS clients, which check the form of a slug.
// What it prints goes to out (main: os.Stdout).
func runDiscover(ctx context.Context, db *sql.DB, sources map[string]source.Source, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(discoverUsage)
	}
	if args[0] == "unsupported" {
		return runDiscoverUnsupported(ctx, db, args[1:], out)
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
	Added            int      // new candidates
	AlreadyCompany   int      // in the company list already
	AlreadyCandidate int      // a candidate already, also by an earlier line of the file
	InvalidLines     []string // `line 17: unknown ats "greenhous"`
}

// print writes the numbers in one line, then one line per invalid line.
func (summary importSummary) print(out io.Writer) {
	fmt.Fprintf(out, "discover import: added=%d company=%d candidate=%d invalid=%d\n",
		summary.Added, summary.AlreadyCompany, summary.AlreadyCandidate, len(summary.InvalidLines))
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
			Name:   removeHiddenCharacters(strings.Join(words[2:], " ")),
			Source: "file:" + filepath.Base(path),
		}, now)
		if err != nil {
			return importSummary{}, fmt.Errorf("line %d: %w", lineNumber, err)
		}
		switch answer {
		case store.NewlyInserted:
			summary.Added++
		case store.AlreadyCompany:
			summary.AlreadyCompany++
		case store.AlreadyCandidate:
			summary.AlreadyCandidate++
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
	ats, slug, name := words[0], words[1], strings.Join(words[2:], " ")
	if !slices.Contains(store.KnownATS(), ats) {
		return fmt.Errorf("%w %q", store.ErrUnknownATS, ats)
	}
	if utf8.RuneCountInString(slug) > maxBoardFieldLength || utf8.RuneCountInString(name) > maxBoardFieldLength {
		return fmt.Errorf("the slug or the name is longer than %d characters", maxBoardFieldLength)
	}
	if err := board.CheckSlug(sources, ats, slug); err != nil {
		return err
	}
	if strings.ContainsFunc(slug, isHiddenCharacter) {
		return fmt.Errorf("%s slug %q has a hidden character", ats, slug)
	}
	return nil
}

// isHiddenCharacter reports whether r changes how a text looks without
// showing itself: a control character (the start of a terminal color), a
// format character (a zero-width space), or a byte that is no UTF-8.
func isHiddenCharacter(r rune) bool {
	return r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf)
}

// removeHiddenCharacters cleans a name from a public file: "Ex\u200bample" →
// "Example". A board is not lost for its name; a slug must be exact.
func removeHiddenCharacters(text string) string {
	return strings.Map(func(r rune) rune {
		if isHiddenCharacter(r) {
			return -1 // drops it
		}
		return r
	}, text)
}
