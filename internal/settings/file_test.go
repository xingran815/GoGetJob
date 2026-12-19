package settings

// Rules of a saved file (issue #76):
//
//	a save needs the fingerprint of the file it was made from
//	the replaced text becomes an old version; the last 20 are kept
//	a reader never sees a part of a file
//	a refused save changes nothing
//
// All texts are made up.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

// newTestFile returns a file that holds text.
func newTestFile(t *testing.T, text string) *File {
	t.Helper()
	folder := t.TempDir()
	path := filepath.Join(folder, "profile.md")
	if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	return NewFile(path, filepath.Join(folder, "versions", "profile"))
}

func mustRead(t *testing.T, file *File) Content {
	t.Helper()
	content, err := file.Read()
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func mustSave(t *testing.T, file *File, text string, now time.Time) {
	t.Helper()
	if err := file.Save(text, mustRead(t, file).Fingerprint, now); err != nil {
		t.Fatal(err)
	}
}

func mustListVersions(t *testing.T, file *File) []string {
	t.Helper()
	names, err := file.Versions()
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestFile_SaveKeepsTheOldTextAsAVersion(t *testing.T) {
	file := newTestFile(t, "first\n")

	mustSave(t, file, "second\n", testNow)
	mustSave(t, file, "third\n", testNow) // the same moment: both versions stay

	if got := mustRead(t, file).Text; got != "third\n" {
		t.Errorf("file = %q, want the new text", got)
	}
	names := mustListVersions(t, file)
	if len(names) != 2 {
		t.Fatalf("versions = %q, want 2", names)
	}
	for i, want := range []string{"second\n", "first\n"} { // the newest first
		if got, err := file.ReadVersion(names[i]); err != nil || got != want {
			t.Errorf("version %s = %q, %v; want %q", names[i], got, err, want)
		}
	}
	if savedAt, err := VersionTime(names[1]); err != nil || !savedAt.Equal(testNow) {
		t.Errorf("VersionTime = %v, %v; want %v", savedAt, err, testNow)
	}
	info, err := os.Stat(file.Path())
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("permissions = %v, %v; want the old ones, 0640", info.Mode().Perm(), err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(file.Path()), ".*")); len(leftovers) > 0 {
		t.Errorf("left behind: %q", leftovers)
	}
}

func TestFile_SaveOverAChangedFileIsRefused(t *testing.T) {
	file := newTestFile(t, "first\n")
	editedFrom := mustRead(t, file).Fingerprint
	mustSave(t, file, "from the other tab\n", testNow)

	err := file.Save("mine\n", editedFrom, testNow)

	if !errors.Is(err, ErrChangedMeanwhile) {
		t.Errorf("err = %v, want ErrChangedMeanwhile", err)
	}
	if got := mustRead(t, file).Text; got != "from the other tab\n" {
		t.Errorf("file = %q, want it unchanged", got)
	}
	if names := mustListVersions(t, file); len(names) != 1 {
		t.Errorf("versions = %q, want only the one of the first save", names)
	}
}

func TestFile_SameTextAgainChangesNothing(t *testing.T) {
	file := newTestFile(t, "first\n")
	editedFrom := mustRead(t, file).Fingerprint
	for range 2 { // the second click
		if err := file.Save("second\n", editedFrom, testNow); err != nil {
			t.Fatal(err)
		}
	}
	if names := mustListVersions(t, file); len(names) != 1 {
		t.Errorf("versions = %q, want 1", names)
	}
}

func TestFile_Keeps20Versions(t *testing.T) {
	file := newTestFile(t, "text 0")
	for i := 1; i <= 25; i++ {
		mustSave(t, file, fmt.Sprintf("text %d", i), testNow.Add(time.Duration(i)*time.Minute))
	}
	names := mustListVersions(t, file)
	if len(names) != 20 {
		t.Fatalf("%d versions, want 20", len(names))
	}
	newest, _ := file.ReadVersion(names[0])
	oldest, _ := file.ReadVersion(names[19])
	if newest != "text 24" || oldest != "text 5" {
		t.Errorf("newest = %q, oldest = %q; want text 24 and text 5", newest, oldest)
	}

	mustSave(t, file, "text 26", testNow) // the clock was set back
	names = mustListVersions(t, file)
	if newest, _ := file.ReadVersion(names[0]); newest != "text 25" || len(names) != 20 {
		t.Errorf("after a clock set back: %d versions, the newest %q; want 20 and text 25", len(names), newest)
	}
}

func TestFile_MissingFileIsCreated(t *testing.T) {
	folder := t.TempDir()
	file := NewFile(filepath.Join(folder, "new", "profile.md"), filepath.Join(folder, "versions"))

	mustSave(t, file, "first\n", testNow)

	if got := mustRead(t, file).Text; got != "first\n" {
		t.Errorf("file = %q", got)
	}
	if names := mustListVersions(t, file); len(names) != 0 {
		t.Errorf("versions = %q, want none: there was no old text", names)
	}
	if info, err := os.Stat(file.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("permissions = %v, %v; want 0600", info.Mode().Perm(), err)
	}
}

func TestFile_VersionNameLeadsToNoOtherFile(t *testing.T) {
	file := newTestFile(t, "first\n")
	mustSave(t, file, "second\n", testNow)
	secret := filepath.Join(filepath.Dir(file.Path()), ".env")
	if err := os.WriteFile(secret, []byte("KEY=made-up"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../../.env", secret, "", ".", "20260101T000000.000Z"} {
		if text, err := file.ReadVersion(name); !errors.Is(err, ErrUnknownVersion) || text != "" {
			t.Errorf("ReadVersion(%q) = %q, %v; want ErrUnknownVersion", name, text, err)
		}
	}
}

// The file gets saved all the time while a reader, like the poll, opens it:
// the reader sees one of the two texts, never a part or nothing.
func TestFile_ReaderNeverSeesHalfAFile(t *testing.T) {
	texts := []string{strings.Repeat("a", 300_000), strings.Repeat("b", 200_000)}
	file := newTestFile(t, texts[0])
	stop, saverIsDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(saverIsDone)
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := replaceFile(file.Path(), texts[i%2]); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 300 {
		if got := mustRead(t, file).Text; got != texts[0] && got != texts[1] {
			t.Errorf("read %d bytes that are neither of the two texts", len(got))
			break
		}
	}
	close(stop)
	<-saverIsDone
}

// Two tabs save at the same moment: one wins, the other is told.
func TestFile_OnlyOneOfManySavesAtOnceWorks(t *testing.T) {
	file := newTestFile(t, "old")
	content, err := file.Read()
	if err != nil {
		t.Fatal(err)
	}
	const saveCount = 20
	results := make(chan error, saveCount)
	for n := range saveCount {
		go func() { results <- file.Save(fmt.Sprintf("text %d", n), content.Fingerprint, testNow) }()
	}
	worked := 0
	for range saveCount {
		switch err := <-results; {
		case err == nil:
			worked++
		case !errors.Is(err, ErrChangedMeanwhile):
			t.Errorf("err = %v, want ErrChangedMeanwhile", err)
		}
	}
	if names := mustListVersions(t, file); worked != 1 || len(names) != 1 {
		t.Errorf("%d saves worked, %d old versions; want 1 and 1", worked, len(names))
	}
}
