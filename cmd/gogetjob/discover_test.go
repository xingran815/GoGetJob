package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gogetjob/internal/discover"
	"gogetjob/internal/source"
	"gogetjob/internal/store"
)

// Rules for `gogetjob discover import <file>` (#98):
//   - one board per line, "<ats> <slug> [name ...]"; a word that starts with
//     "#" and all after it are a comment; empty lines are nothing;
//   - each board becomes a candidate: status new, source "file:<file name>";
//   - a board that is a company or a candidate already is only counted;
//   - an invalid line is reported with its number, the others are imported;
//   - no request is sent.

// runImport writes content to boards.txt, imports it into db and returns
// what the command printed. The ATS clients refuse every request, and the
// test fails when one was tried.
func runImport(t *testing.T, db *sql.DB, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boards.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	offline := &offlineClient{}
	sources := initSources(offline.httpClient(), 0, nil, source.JSONLDConfig{})
	var printed bytes.Buffer

	if err := runDiscover(context.Background(), db, sources, []string{"import", path}, &printed); err != nil {
		t.Fatalf("discover import: %v, want nil", err)
	}

	if requests := offline.requests.Load(); requests != 0 {
		t.Errorf("%d requests sent, want 0", requests)
	}
	return printed.String()
}

// listNewCandidates returns the new candidates in the order they were
// added, each as "ats slug|name|source".
func listNewCandidates(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT ats || ' ' || slug || '|' || COALESCE(name, 'NULL') || '|' || source
		FROM candidates
		WHERE status = 'new'
		ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return candidates
}

// All boards are made up.
func TestDiscoverImport_ReadsOneBoardPerLine(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string // as listNewCandidates returns them
	}{
		// --- the words of a line ---
		{"name with spaces", "greenhouse example-co Example Compute Co\n",
			[]string{"greenhouse example-co|Example Compute Co|file:boards.txt"}},
		{"a missing name stays empty", "lever example-co\n",
			[]string{"lever example-co|NULL|file:boards.txt"}},
		{"several spaces and tabs between the words", "  lever \t example-co   Example \t Co  \n",
			[]string{"lever example-co|Example Co|file:boards.txt"}},
		{"hidden characters and broken UTF-8 are left out of the name", "lever example-co Ex\u200bam\x1bple\xff Co\n",
			[]string{"lever example-co|Example Co|file:boards.txt"}},
		{"a name of 500 characters is not too long", "lever example-co " + strings.Repeat("ü", 500) + "\n",
			[]string{"lever example-co|" + strings.Repeat("ü", 500) + "|file:boards.txt"}},
		// --- comments ---
		{"comment lines and empty lines are no boards", "# a list\n\n   \n  # more\n#lever example-co\n", nil},
		{"comment after the name", "lever example-co Example Co # found by hand\n",
			[]string{"lever example-co|Example Co|file:boards.txt"}},
		{"comment after the slug", "lever example-co # no name yet\n",
			[]string{"lever example-co|NULL|file:boards.txt"}},
		// No "#" in a test name: it gets into the path of the test database,
		// and SQLite cuts the path there.
		{"hash sign inside a word is no comment", "jsonld https://jobs.example.com/sitemap.xml#/job/ Example C# Co\n",
			[]string{"jsonld https://jobs.example.com/sitemap.xml#/job/|Example C# Co|file:boards.txt"}},
		// --- the file ---
		{"last line without a line break", "lever one-co\nlever two-co",
			[]string{"lever one-co|NULL|file:boards.txt", "lever two-co|NULL|file:boards.txt"}},
		{"file saved on Windows: byte order mark, \\r\\n", "\ufefflever one-co One\r\nlever two-co\r\n",
			[]string{"lever one-co|One|file:boards.txt", "lever two-co|NULL|file:boards.txt"}},
		{"empty file", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)

			printed := runImport(t, db, tt.content)

			if got := listNewCandidates(t, db); !slices.Equal(got, tt.want) {
				t.Errorf("candidates = %q, want %q", got, tt.want)
			}
			wantPrinted := fmt.Sprintf("discover import: added=%d company=0 candidate=0 invalid=0\n", len(tt.want))
			if printed != wantPrinted {
				t.Errorf("printed %q, want %q", printed, wantPrinted)
			}
		})
	}
}

// The vet takes the oldest candidates first, so the time must be right.
func TestDiscoverImport_SavesWhenTheBoardWasFound(t *testing.T) {
	db := newTestDB(t)
	start := time.Now().Truncate(time.Second) // the database stores whole seconds

	runImport(t, db, "lever example-co\n") // made up

	candidate, err := store.LoadCandidate(context.Background(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	foundAt, err := time.Parse(time.RFC3339, candidate.FoundAt)
	if err != nil || foundAt.Before(start) || foundAt.After(time.Now()) {
		t.Errorf("found at %q (%v), want the time of the import, %v", candidate.FoundAt, err, start)
	}
}

func TestDiscoverImport_SameFileTwiceAddsNothing(t *testing.T) {
	db := newTestDB(t)
	const boards = "greenhouse example-co Example Co\nworkday acme/wd1/AcmeCareers\n" // made up

	runImport(t, db, boards)
	printed := runImport(t, db, boards)

	if want := "discover import: added=0 company=0 candidate=2 invalid=0\n"; printed != want {
		t.Errorf("second import printed %q, want %q", printed, want)
	}
	if got := listNewCandidates(t, db); len(got) != 2 {
		t.Errorf("candidates = %q, want the 2 of the first import", got)
	}
}

func TestDiscoverImport_ACompanyIsCountedNotInserted(t *testing.T) {
	db := newTestDB(t)
	if _, err := store.AddCompany(context.Background(), db, "Example Co", "greenhouse", "example-co"); err != nil { // made up
		t.Fatal(err)
	}

	printed := runImport(t, db, "greenhouse example-co Example Co\nlever example-co\n")

	if want := "discover import: added=1 company=1 candidate=0 invalid=0\n"; printed != want {
		t.Errorf("printed %q, want %q", printed, want)
	}
	if got, want := listNewCandidates(t, db), []string{"lever example-co|NULL|file:boards.txt"}; !slices.Equal(got, want) {
		t.Errorf("candidates = %q, want %q", got, want)
	}
}

func TestDiscoverImport_InvalidLinesAreReportedTheOthersImported(t *testing.T) {
	db := newTestDB(t)
	tooLongForAScanner := strings.Repeat("x", 100_000) // bufio.Scanner stops at 64 KiB
	lines := []string{                                 // made up
		"# line 1 is a comment, and it counts",
		"lever first-co",
		"greenhous example-co",
		"greenhouse",
		"workday acme",
		"jsonld http://jobs.example.com/sitemap.xml",
		tooLongForAScanner,
		"greenhouse # the slug is missing",
		"lever exam\u200bple-co",
		"personio example.com/a",
		"lever " + strings.Repeat("s", 501),
		"lever long-name-co " + strings.Repeat("n", 501),
		"lever last-co",
	}

	printed := strings.Split(runImport(t, db, strings.Join(lines, "\n")), "\n")

	wantStarts := []string{
		"discover import: added=2 company=0 candidate=0 invalid=10",
		`line 3: unknown ats "greenhous"`,
		"line 4: the slug is missing, want <ats> <slug> [name ...]",
		`line 5: workday slug "acme": `,
		`line 6: jsonld slug "http://jobs.example.com/sitemap.xml": `,
		"line 7: the slug is missing",
		"line 8: the slug is missing",
		`line 9: lever slug "exam\u200bple-co" has a hidden character`,
		`line 10: personio slug "example.com/a": only letters, digits and - are allowed`,
		"line 11: the slug or the name is longer than 500 characters",
		"line 12: the slug or the name is longer than 500 characters",
		"", // after the last line break
	}
	if len(printed) != len(wantStarts) {
		t.Fatalf("printed %d lines, want %d:\n%.2000s", len(printed), len(wantStarts), strings.Join(printed, "\n"))
	}
	for i, wantStart := range wantStarts {
		if !strings.HasPrefix(printed[i], wantStart) {
			t.Errorf("printed line %d = %q, want it to start with %q", i+1, printed[i], wantStart)
		}
	}
	if !strings.Contains(printed[3], "tenant/wdN/site") {
		t.Errorf("printed %q, want it to name the form tenant/wdN/site", printed[3])
	}
	want := []string{"lever first-co|NULL|file:boards.txt", "lever last-co|NULL|file:boards.txt"}
	if got := listNewCandidates(t, db); !slices.Equal(got, want) {
		t.Errorf("candidates = %q, want %q", got, want)
	}
}

// The example file shows every ATS, and each of its lines is valid.
func TestDiscoverImport_TheExampleFileIsValid(t *testing.T) {
	example, err := os.ReadFile("../../docs/boards.example.txt")
	if err != nil {
		t.Fatal(err)
	}
	db := newTestDB(t)

	printed := runImport(t, db, string(example))

	if !strings.HasSuffix(printed, " company=0 candidate=0 invalid=0\n") {
		t.Errorf("printed %q, want only added boards", printed)
	}
	candidates := strings.Join(listNewCandidates(t, db), "\n")
	for _, ats := range store.KnownATS() {
		if !strings.Contains("\n"+candidates, "\n"+ats+" ") {
			t.Errorf("no board of %s in the example file", ats)
		}
	}
}

func TestRunDiscover_WrongArgumentsAndAMissingFileAreErrors(t *testing.T) {
	missingFile := filepath.Join(t.TempDir(), "no-such-file.txt")
	tests := []struct {
		name    string
		args    []string
		wantErr string // a part of the error
	}{
		{"no command", nil, "usage:"},
		{"unknown command", []string{"imprt", "boards.txt"}, `unknown discover command "imprt"`},
		{"import without a file", []string{"import"}, "usage:"},
		{"import of two files", []string{"import", "a.txt", "b.txt"}, "usage:"},
		{"import of a missing file", []string{"import", missingFile}, "no-such-file.txt"},
		{"import of a folder", []string{"import", t.TempDir()}, "discover import: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var printed bytes.Buffer

			err := runDiscover(context.Background(), newTestDB(t), nil, tt.args, &printed)

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if printed.Len() != 0 {
				t.Errorf("printed %q, want nothing", printed.String())
			}
		})
	}
}

func TestParseDiscoverFlags(t *testing.T) {
	for _, tt := range []struct {
		name      string
		args      []string
		wantNoAdd bool
		wantErr   string // a part of the error; "" = none
	}{
		{"without a flag boards are added", nil, false, ""},
		{"-no-add", []string{"-no-add"}, true, ""},
		{"a misspelt flag", []string{"-noadd"}, false, "-noadd"},
		{"a word after the flag", []string{"-no-add", "import"}, false, `unexpected argument "import"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAdd, err := parseDiscoverFlags(tt.args)
			if noAdd != tt.wantNoAdd || (err == nil) != (tt.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("parseDiscoverFlags(%q) = %v, %v; want %v and an error with %q", tt.args, noAdd, err, tt.wantNoAdd, tt.wantErr)
			}
		})
	}
}

// A database error is not an invalid line: it stops the import and names
// the line.
func TestDiscoverImport_ADatabaseErrorStopsTheImport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boards.txt")
	if err := os.WriteFile(path, []byte("# made up\nlever example-co\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := newTestDB(t)
	db.Close()

	err := runDiscover(context.Background(), db, nil, []string{"import", path}, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want a database error that names line 2", err)
	}
}

// twoRequestBoard plays a client that sends two requests per board and notes
// when they went out.
type twoRequestBoard struct{ sentAt []time.Time }

func (b *twoRequestBoard) Name() string { return "lever" }

func (b *twoRequestBoard) Fetch(ctx context.Context, _ string) ([]source.Job, error) {
	for range 2 {
		if err := source.WaitBeforeRequest(ctx); err != nil {
			return nil, err
		}
		b.sentAt = append(b.sentAt, time.Now())
	}
	return nil, nil
}

// The pause of the config file reaches the requests (#100). A real clock:
// internal/discover/run_test.go has the exact rules.
func TestDiscover_PausesAsTheConfigFileSays(t *testing.T) {
	configPath, prefilterPath := writeVetFiles(t, "  request_delay: 60ms\n  request_jitter: 20ms\n  poll_lock: \"\"\n")
	cfg, err := loadDiscoverConfig(configPath, prefilterPath)
	if err != nil {
		t.Fatal(err)
	}
	client := &twoRequestBoard{}
	cfg.Vet.Sources = map[string]source.Source{"lever": client}
	db := newTestDB(t)
	runImport(t, db, "lever one-co\nlever two-co\n") // made up

	if _, err := discover.Run(t.Context(), db, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}

	if len(client.sentAt) != 4 {
		t.Fatalf("%d requests, want 4: 2 boards with 2 each", len(client.sentAt))
	}
	for i := 1; i < len(client.sentAt); i++ {
		if gap := client.sentAt[i].Sub(client.sentAt[i-1]); gap < 60*time.Millisecond {
			t.Errorf("request %d came %v after the one before, want at least 60ms", i+1, gap)
		}
	}
}
