package main

// Tests for issue #76: the page /profile with the files and the readers of
// the real poll. The page itself is tested in
// internal/web/profile_page_test.go. All texts and jobs are made up.

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gogetjob/internal/board"
	"gogetjob/internal/settings"
	"gogetjob/internal/source"
	"gogetjob/internal/web"
)

// The line numbers are what the owner needs to find a mistake in a long list.
func TestParsePrefilter_ErrorNamesTheLine(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{"unknown key", "title_drop: [a]\n\ntitle_dropp: [b]\n", "line 3: field title_dropp not found"},
		{"unknown key in a block", "location:\n  keep: [a]\n  kep: [b]\n", "line 3: field kep not found"},
		{"a word instead of a list", "title_drop: [a]\nboost: zorb\n", "line 2: cannot unmarshal"},
		{"the same key twice", "title_drop: [a]\ntitle_drop: [b]\n", "line 2: mapping key"},
		{"wrong indentation", "# words\ntitle_drop:\n  - a\n b\n", "line 4: "},
		{"first line broken", "title_drop: boost: [a]\n", "line 1: mapping values are not allowed"},
		{"bracket that never closes", "boost: [b]\ntitle_drop: [a\nlocation:\n  keep: [c]\n", "line 2: "},
		{"mistake inside a long list", "boost: [b]\ntitle_drop: [\n  recruiter,\n  @sales,\n  intern\n]\n", "lines 2 to 4: "},
		{"quote that never closes", "boost: [b]\ntitle_drop: [\"a]\nlocation:\n  keep: [c]\n", "line 2: "},
		{"bracket that never closes, very long list", "boost: [b]\ntitle_drop: [\n" + strings.Repeat("  zorb,\n", 2000), "lines 1 to 200"},
		{"tab", "title_drop:\n  - a\n\tboost: [b]\n", "line 3: "},
		{"last line broken, no line break", "title_drop: [a]\nboost", "line 2: "},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parsePrefilter("prefilter.yaml", []byte(test.text))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("err = %v, want it to contain %q", err, test.want)
			}
		})
	}
}

var hiddenFieldPattern = regexp.MustCompile(`(?s)<input type="hidden" name="(\w+)" value="([^"]*)">`)

// postProfileForm sends a form of the page and returns the answer.
func postProfileForm(handler http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Host = "localhost:8080"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, request)
	return answer
}

// editOnPage previews and saves one part, as the owner does. The form gets the
// fingerprint of the file as it is now.
func editOnPage(t *testing.T, handler http.Handler, file *settings.File, part string, form url.Values) {
	t.Helper()
	content, err := file.Read()
	if err != nil {
		t.Fatal(err)
	}
	form.Set("edited_from", content.Fingerprint)
	preview := postProfileForm(handler, "/profile/"+part+"/preview", form)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview of %s: status %d; page:\n%s", part, preview.Code, preview.Body)
	}
	saveForm := url.Values{}
	for _, field := range hiddenFieldPattern.FindAllStringSubmatch(preview.Body.String(), -1) {
		saveForm.Set(field[1], html.UnescapeString(field[2]))
	}
	if saved := postProfileForm(handler, "/profile/"+part, saveForm); saved.Code != http.StatusSeeOther {
		t.Fatalf("save of %s: status %d; page:\n%s", part, saved.Code, saved.Body)
	}
}

// Each part has its own folder: an old word list must never be offered as an
// old scoring profile.
func TestNewProfileFiles_OldVersionsAreNextToTheDatabase(t *testing.T) {
	folder := t.TempDir()
	inFolder := func(name string) string { return filepath.Join(folder, name) }
	files := newProfileFiles(inFolder("data/test.db"), inFolder("config.yaml"), inFolder("prefilter.yaml"), inFolder("score-profile.md"))
	for wantFolder, file := range map[string]*settings.File{
		"data/versions/score-profile": files.ScoreProfile,
		"data/versions/word-lists":    files.WordLists,
		"data/versions/config":        files.Config,
	} {
		if err := os.MkdirAll(inFolder(wantFolder), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inFolder(wantFolder), "20261212T080000.000Z"), []byte(wantFolder), 0o600); err != nil {
			t.Fatal(err)
		}
		names, err := file.Versions()
		if err != nil || len(names) != 1 {
			t.Errorf("%s: versions = %q, %v; want the one in %s", file.Path(), names, err, wantFolder)
		}
	}
}

// All three parts are changed on the page. Then a poll reads the same paths:
// a new word drops one job, the new profile is in the prompt, and the new
// line lets no alert through that the old one would have sent.
func TestProfilePage_NextPollUsesWhatWasSaved(t *testing.T) {
	db := newTestDB(t)
	exampleCo := addCompany(t, db, "exampleco")
	zorbJob := source.Job{SourceJobID: "3", Title: "Zorb Engineer", Location: "Remote", URL: "https://example.com/jobs/3", Description: "Zorbs."}
	fake := newFakeSource()
	fake.setJobs("exampleco", keptJob, zorbJob)
	startFakeClaudeAPI(t)
	captureLog(t)
	profilePath := writeTestFile(t, "score-profile.md", testScoreProfile)
	prefilterPath := writeWordLists(t, wordLists)
	configPath := writeTestFile(t, "config.yaml", "notify:\n  # my line\n  max_per_run: 5\n")
	files := newProfileFiles(filepath.Join(t.TempDir(), "test.db"), configPath, prefilterPath, profilePath)
	handler := web.NewHandler(db, []string{"localhost:8080"}, board.Reader{}, files)

	editOnPage(t, handler, files.ScoreProfile, "score-profile", url.Values{"text": {"I like zorbs.\n"}})
	editOnPage(t, handler, files.WordLists, "word-lists", url.Values{"text": {strings.Replace(wordLists, "recruiter", "recruiter, zorb", 1)}})
	editOnPage(t, handler, files.Config, "alert-line", url.Values{"min_overall": {"9.5"}, "top_overall": {"9.8"}})

	notifyCfg, err := loadNotifyConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if notifyCfg.MinOverall != 9.5 || notifyCfg.TopOverall != 9.8 || notifyCfg.MaxPerRun != 5 {
		t.Errorf("notify config = %+v, want 9.5, 9.8 and the old max_per_run 5", notifyCfg)
	}
	sender := &recordingSender{}
	notifyCfg.Sender = sender
	if err := runPoll(t.Context(), db, newTestPoller(db, fake), prefilterPath, testDetailConfig(fake), testScoreConfig(), notifyCfg); err != nil {
		t.Fatal(err)
	}
	if row := getStage(t, db, exampleCo, zorbJob.SourceJobID); row.State != stateFilteredOut || row.Reason.String != "title: zorb" {
		t.Errorf("the job with the new word is %s (%s), want it dropped", row.State, row.Reason.String)
	}
	if row := getStage(t, db, exampleCo, keptJob.SourceJobID); row.State != stateScored || len(sender.alerts) != 0 {
		t.Errorf("the other job is %s with %d alerts; want scored (overall 9) and no alert", row.State, len(sender.alerts))
	}
	scorer, err := buildScorer(configPath, profilePath)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := scorer.Score(t.Context(), testJobToScore)
	if err != nil || !strings.HasSuffix(answer.Facts.SystemPrompt, "I like zorbs.") {
		t.Errorf("err = %v; the prompt does not end with the new profile", err)
	}
}

// The page refuses what the poll would refuse, with the line.
func TestProfilePage_UsesTheReadersOfThePoll(t *testing.T) {
	prefilterPath, configPath := writeWordLists(t, wordLists), writeTestFile(t, "config.yaml", "")
	files := newProfileFiles(filepath.Join(t.TempDir(), "test.db"), configPath, prefilterPath, writeTestFile(t, "score-profile.md", testScoreProfile))
	handler := web.NewHandler(newTestDB(t), []string{"localhost:8080"}, board.Reader{}, files)

	for _, test := range []struct {
		part string
		form url.Values
		want string
	}{
		{"word-lists", url.Values{"text": {"title_drop: [a]\ntitle_dropp: [b]\n"}}, "line 2: field title_dropp not found"},
		{"word-lists", url.Values{"text": {"boost: [a]\n"}}, "every word list is empty"},
		{"alert-line", url.Values{"min_overall": {"6"}, "top_overall": {"10.5"}}, "notify.top_overall: must be in 0 to 10"},
		{"alert-line", url.Values{"min_overall": {"-1"}, "top_overall": {"8"}}, "notify.min_overall: must be in 0 to 10"},
		{"alert-line", url.Values{"min_overall": {"NaN"}, "top_overall": {"8"}}, "Not saved"},
		{"alert-line", url.Values{"min_overall": {"inf"}, "top_overall": {"8"}}, "Not saved"},
	} {
		answer := postProfileForm(handler, "/profile/"+test.part+"/preview", test.form)
		if page := html.UnescapeString(answer.Body.String()); answer.Code != http.StatusBadRequest || !strings.Contains(page, test.want) {
			t.Errorf("%s %v: status %d, want 400 and %q; page:\n%s", test.part, test.form, answer.Code, test.want, page)
		}
	}
	for path, want := range map[string]string{prefilterPath: wordLists, configPath: ""} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want it unchanged", path, got, err)
		}
	}
}
