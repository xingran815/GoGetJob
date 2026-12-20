package web

// Rules of the profile page (issue #76):
//
//	nothing is saved without a preview of exactly this text
//	a text the poll would refuse is refused, and the file stays as it is
//	a save over a file that changed in between is refused; the text is not lost
//	every save keeps the old version, and an old version comes back the same way
//	a form from another site, or through a foreign host name, is refused
//	config.yaml is never shown: only its two alert thresholds
//
// All texts and jobs here are made up. The readers are small ones of this
// file; cmd/gogetjob/profile_test.go checks the page with those of the poll.

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"gogetjob/internal/board"
	"gogetjob/internal/match"
	"gogetjob/internal/settings"
	"gogetjob/internal/store"
)

const (
	testProfileText = "# About me\nI like GPUs.\n"
	testListsText   = "# my lists\ntitle_drop: [recruiter] # never\n"
	testConfigText  = "# settings\nnotify:\n  min_overall: 6.0  # my line\n  base_url: http://jobs.example.test:8080\n"
	testOwnHost     = "jobs.example.test"
)

// profileTest is one running web UI with three files in a temp folder.
type profileTest struct {
	t       *testing.T
	db      *sql.DB
	folder  string
	files   ProfileFiles
	handler http.Handler
}

func newProfileTest(t *testing.T) *profileTest {
	db, _ := newTestDB(t)
	test := &profileTest{t: t, db: db, folder: t.TempDir()}
	newFile := func(name, text string) *settings.File {
		test.write(name, text)
		return settings.NewFile(filepath.Join(test.folder, name), filepath.Join(test.folder, "versions", name))
	}
	test.files = ProfileFiles{
		ScoreProfile:   newFile("score-profile.md", testProfileText),
		WordLists:      newFile("prefilter.yaml", testListsText),
		Config:         newFile("config.yaml", testConfigText),
		ParseWordLists: parseTestLists,
		ParseNotify:    parseTestNotify,
		OwnHostName:    testOwnHost,
	}
	test.restart()
	return test
}

// restart gives the test a new handler, as a restart of serve does.
func (test *profileTest) restart() {
	// The names serve answers (onlyAllowedHosts); the tests ask under each.
	allowedHosts := []string{testOwnHost, testOwnHost + ":8080", "100.64.0.7:8080", "[::1]:8080", "localhost:8080"}
	test.handler = NewHandler(test.db, allowedHosts, board.Reader{}, test.files)
}

func parseTestLists(text string) (cfg match.PrefilterConfig, err error) {
	if err := yaml.Unmarshal([]byte(text), &cfg); err != nil {
		return cfg, err
	}
	if cfg.IsEmpty() {
		return cfg, errors.New("every word list is empty")
	}
	return cfg, nil
}

func parseTestNotify(configText string) (match.NotifyConfig, error) {
	var config struct {
		Notify struct {
			MinOverall float64 `yaml:"min_overall"`
			TopOverall float64 `yaml:"top_overall"`
		} `yaml:"notify"`
	}
	config.Notify.MinOverall, config.Notify.TopOverall = 6, 8
	if err := yaml.Unmarshal([]byte(configText), &config); err != nil {
		return match.NotifyConfig{}, err
	}
	if config.Notify.MinOverall > 10 {
		return match.NotifyConfig{}, errors.New("notify.min_overall: must be in 0 to 10")
	}
	return match.NotifyConfig{MinOverall: config.Notify.MinOverall, TopOverall: config.Notify.TopOverall, MaxPerRun: 10}, nil
}

func (test *profileTest) write(name, text string) {
	test.t.Helper()
	if err := os.WriteFile(filepath.Join(test.folder, name), []byte(text), 0o600); err != nil {
		test.t.Fatal(err)
	}
}

func (test *profileTest) wantFile(name, want string) {
	test.t.Helper()
	got, err := os.ReadFile(filepath.Join(test.folder, name))
	if err != nil {
		test.t.Fatal(err)
	}
	if string(got) != want {
		test.t.Errorf("%s holds:\n%s\nwant:\n%s", name, got, want)
	}
}

// get returns the page as the reader sees the text.
func (test *profileTest) get(path string) string {
	test.t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Host = testOwnHost + ":8080"
	answer := httptest.NewRecorder()
	test.handler.ServeHTTP(answer, request)
	if answer.Code != http.StatusOK {
		test.t.Fatalf("GET %s: status %d; body:\n%s", path, answer.Code, answer.Body)
	}
	return html.UnescapeString(answer.Body.String())
}

// post sends form as a browser does on our own page: "\r\n" for each line break.
func (test *profileTest) post(path string, form url.Values) *httptest.ResponseRecorder {
	test.t.Helper()
	sent := url.Values{}
	for name, values := range form {
		sent.Set(name, strings.ReplaceAll(values[0], "\n", "\r\n"))
	}
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(sent.Encode()))
	request.Host = testOwnHost + ":8080"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer := httptest.NewRecorder()
	test.handler.ServeHTTP(answer, request)
	return answer
}

// editForm is the form of part as a page opened now sends it, with the fields
// of changes on top.
func (test *profileTest) editForm(part string, changes url.Values) url.Values {
	test.t.Helper()
	content, err := test.files.file(part).Read()
	if err != nil {
		test.t.Fatal(err)
	}
	if !strings.Contains(test.get("/profile"), `name="edited_from" value="`+content.Fingerprint+`"`) {
		test.t.Fatalf("the page does not hold the fingerprint of %s", part)
	}
	form := url.Values{"edited_from": {content.Fingerprint}}
	for name, values := range changes {
		form[name] = values
	}
	return form
}

var hiddenFieldPattern = regexp.MustCompile(`(?s)<input type="hidden" name="(\w+)" value="([^"]*)">`)

// preview sends form to the preview of part and returns the page and the form
// behind its button "Save".
func (test *profileTest) preview(part string, form url.Values) (page string, saveForm url.Values) {
	test.t.Helper()
	answer := test.post("/profile/"+part+"/preview", form)
	if answer.Code != http.StatusOK {
		test.t.Fatalf("preview: status %d; body:\n%s", answer.Code, html.UnescapeString(answer.Body.String()))
	}
	saveForm = url.Values{}
	for _, field := range hiddenFieldPattern.FindAllStringSubmatch(answer.Body.String(), -1) {
		saveForm.Set(field[1], html.UnescapeString(field[2]))
	}
	return html.UnescapeString(answer.Body.String()), saveForm
}

func wantSaved(t *testing.T, answer *httptest.ResponseRecorder, part string) {
	t.Helper()
	if want := "/profile?saved=" + part + "#" + part; answer.Code != http.StatusSeeOther || answer.Header().Get("Location") != want {
		t.Fatalf("status %d, Location %q; want 303 to %s; body:\n%s", answer.Code, answer.Header().Get("Location"), want,
			html.UnescapeString(answer.Body.String()))
	}
}

// wantRefused checks the status and that the answer says why.
func wantRefused(t *testing.T, answer *httptest.ResponseRecorder, wantStatus int, wantTexts ...string) {
	t.Helper()
	page := html.UnescapeString(answer.Body.String())
	if answer.Code != wantStatus {
		t.Errorf("status = %d, want %d", answer.Code, wantStatus)
	}
	for _, want := range wantTexts {
		if !strings.Contains(page, want) {
			t.Errorf("the answer does not contain %q:\n%s", want, page)
		}
	}
}

// partEdits is one good change of each part.
var partEdits = []struct {
	part, fileName string
	changes        url.Values
	wantFile       string
	wantPreview    []string
}{
	{partScoreProfile, "score-profile.md", url.Values{"text": {"# About me\nI like \"GPUs\" & <MPI>.\n"}},
		"# About me\nI like \"GPUs\" & <MPI>.\n",
		[]string{`removed">− <small>2</small> I like GPUs.`, `added">+ <small>2</small> I like "GPUs" & <MPI>.`, "no scoring call is recorded yet"}},
	{partWordLists, "prefilter.yaml", url.Values{"text": {"# my lists\ntitle_drop: [recruiter, zorb] # never\n"}},
		"# my lists\ntitle_drop: [recruiter, zorb] # never\n",
		[]string{"Would drop 0 jobs", "title_drop: [recruiter, zorb]"}},
	{partAlertLine, "config.yaml", url.Values{"min_overall": {"6,5"}, "top_overall": {"8"}},
		"# settings\nnotify:\n  min_overall: 6.5  # my line\n  base_url: http://jobs.example.test:8080\n",
		[]string{"<td>6</td><td>6.5</td>", "min_overall: 6.5  # my line"}},
}

func TestProfilePage_EachPartIsPreviewedThenSaved(t *testing.T) {
	for _, edit := range partEdits {
		t.Run(edit.part, func(t *testing.T) {
			test := newProfileTest(t)
			before, err := os.ReadFile(filepath.Join(test.folder, edit.fileName))
			if err != nil {
				t.Fatal(err)
			}

			page, saveForm := test.preview(edit.part, test.editForm(edit.part, edit.changes))
			for _, want := range edit.wantPreview {
				if !strings.Contains(page, want) {
					t.Errorf("the preview does not contain %q:\n%s", want, page)
				}
			}
			test.wantFile(edit.fileName, string(before)) // a preview saves nothing

			wantSaved(t, test.post("/profile/"+edit.part, saveForm), edit.part)
			test.wantFile(edit.fileName, edit.wantFile)
			wantSaved(t, test.post("/profile/"+edit.part, saveForm), edit.part) // the second click

			names, err := test.files.file(edit.part).Versions()
			if err != nil || len(names) != 1 {
				t.Fatalf("versions = %q, %v; want the old one", names, err)
			}
			if page := test.get("/profile?saved=" + edit.part); !strings.Contains(page, "✅ Saved") || !strings.Contains(page, "Old versions (1)") {
				t.Errorf("the page does not show the save and the old version:\n%s", page)
			}

			// Bring it back.
			_, saveForm = test.preview(edit.part, test.editForm(edit.part, url.Values{"version": {names[0]}}))
			test.wantFile(edit.fileName, edit.wantFile)
			wantSaved(t, test.post("/profile/"+edit.part, saveForm), edit.part)
			test.wantFile(edit.fileName, strings.Replace(string(before), "6.0", "6", 1))
		})
	}
}

// An old alert line brings back only the two thresholds, not another setting
// that was changed by hand since.
func TestProfilePage_OldAlertLineKeepsOtherSettings(t *testing.T) {
	test := newProfileTest(t)
	_, saveForm := test.preview(partAlertLine, test.editForm(partAlertLine, url.Values{"min_overall": {"7"}, "top_overall": {"9"}}))
	wantSaved(t, test.post("/profile/alert-line", saveForm), partAlertLine)
	test.write("config.yaml", "notify:\n  min_overall: 7\n  top_overall: 9\nworkday:\n  python: new/python\n")
	names, err := test.files.Config.Versions()
	if err != nil || len(names) != 1 {
		t.Fatalf("versions = %q, %v", names, err)
	}

	_, saveForm = test.preview(partAlertLine, test.editForm(partAlertLine, url.Values{"version": {names[0]}}))
	wantSaved(t, test.post("/profile/alert-line", saveForm), partAlertLine)

	test.wantFile("config.yaml", "notify:\n  min_overall: 6\n  top_overall: 8\nworkday:\n  python: new/python\n")
}

// A browser sends "\r\n" for each line break, whatever the file holds.
func TestProfilePage_FileKeepsItsLineBreaks(t *testing.T) {
	test := newProfileTest(t)
	test.write("score-profile.md", "# About me\r\nI like GPUs.\r\n")

	page, saveForm := test.preview(partScoreProfile, test.editForm(partScoreProfile, url.Values{"text": {"# About me\nI like MPI.\n"}}))
	if strings.Contains(page, "</small> # About me") {
		t.Errorf("the preview shows a line that did not change:\n%s", page)
	}
	wantSaved(t, test.post("/profile/"+partScoreProfile, saveForm), partScoreProfile)

	test.wantFile("score-profile.md", "# About me\r\nI like MPI.\r\n")
}

func TestProfilePage_SaveNeedsThePreviewOfThisText(t *testing.T) {
	for _, edit := range partEdits {
		t.Run(edit.part, func(t *testing.T) {
			test := newProfileTest(t)
			before, _ := os.ReadFile(filepath.Join(test.folder, edit.fileName))
			form := test.editForm(edit.part, edit.changes)
			_, saveForm := test.preview(edit.part, form)

			wantRefused(t, test.post("/profile/"+edit.part, form), http.StatusConflict, "no preview yet") // no seal
			otherText := url.Values{"edited_from": saveForm["edited_from"], "seal": saveForm["seal"],
				"text": {"title_drop: [other]\n"}, "min_overall": {"1"}, "top_overall": {"2"}}
			wantRefused(t, test.post("/profile/"+edit.part, otherText), http.StatusConflict, "no preview yet")
			test.restart()
			wantRefused(t, test.post("/profile/"+edit.part, saveForm), http.StatusConflict, "no preview yet")
			test.wantFile(edit.fileName, string(before))
		})
	}
}

func TestProfilePage_BrokenEditIsRefused(t *testing.T) {
	tests := []struct {
		name, part, fileName string
		changes              url.Values
		wantTexts            []string // the reason, and the typed text in the form
	}{
		{"empty profile", partScoreProfile, "score-profile.md", url.Values{"text": {" \n"}}, []string{"the score profile is empty"}},
		{"broken YAML", partWordLists, "prefilter.yaml", url.Values{"text": {"title_drop: [my typed word\n"}}, []string{"yaml", "[my typed word"}},
		{"empty lists", partWordLists, "prefilter.yaml", url.Values{"text": {"# nothing\n"}}, []string{"every word list is empty", "# nothing"}},
		{"line outside 0 to 10", partAlertLine, "config.yaml", url.Values{"min_overall": {"11"}, "top_overall": {"8"}}, []string{"0 to 10", `value="11"`}},
		{"line that is no number", partAlertLine, "config.yaml", url.Values{"min_overall": {"6"}, "top_overall": {"high"}}, []string{"notify.top_overall", `value="high"`}},
		{"more YAML instead of a number", partAlertLine, "config.yaml", url.Values{"min_overall": {"7\nworkday: {python: evil}"}, "top_overall": {"8"}}, []string{"is not a number"}},
		{"nothing changed", partWordLists, "prefilter.yaml", url.Values{"text": {testListsText}}, []string{"Nothing to preview"}},
	}
	for _, refused := range tests {
		t.Run(refused.name, func(t *testing.T) {
			test := newProfileTest(t)
			before, _ := os.ReadFile(filepath.Join(test.folder, refused.fileName))
			form := test.editForm(refused.part, refused.changes)

			wantRefused(t, test.post("/profile/"+refused.part+"/preview", form), http.StatusBadRequest, refused.wantTexts...)

			test.wantFile(refused.fileName, string(before))
			if names, _ := test.files.file(refused.part).Versions(); len(names) != 0 {
				t.Errorf("versions = %q, want none", names)
			}
		})
	}
}

func TestProfilePage_SaveOverAChangedFileIsRefused(t *testing.T) {
	for _, edit := range partEdits {
		t.Run(edit.part, func(t *testing.T) {
			test := newProfileTest(t)
			form := test.editForm(edit.part, edit.changes)
			_, saveForm := test.preview(edit.part, form)
			const fromOtherTab = "title_drop: [other]\n" // also a valid profile and a valid config
			test.write(edit.fileName, fromOtherTab)

			answer := test.post("/profile/"+edit.part, saveForm)
			wantRefused(t, answer, http.StatusConflict, "the file changed after you opened it")
			wantRefused(t, test.post("/profile/"+edit.part+"/preview", form), http.StatusConflict, "the file changed after you opened it")
			test.wantFile(edit.fileName, fromOtherTab)

			now, err := test.files.file(edit.part).Read()
			if err != nil || !strings.Contains(answer.Body.String(), `name="edited_from" value="`+now.Fingerprint+`"`) {
				t.Errorf("err = %v; the form does not start from the file as it is now, so the next preview is refused too", err)
			}
			typed := edit.changes.Get("text") + edit.changes.Get("min_overall")
			if !strings.Contains(html.UnescapeString(answer.Body.String()), typed) {
				t.Errorf("the typed text %q is lost", typed)
			}
		})
	}
}

func TestProfilePage_ChangeItAgainKeepsTheText(t *testing.T) {
	test := newProfileTest(t)
	const text = "\n\n# starts with empty lines\ntitle_drop: [zorb]\n"
	_, saveForm := test.preview(partWordLists, test.editForm(partWordLists, url.Values{"text": {text}}))

	answer := test.post("/profile/word-lists/edit", saveForm)

	// A browser drops the first line break of a textarea.
	if page := answer.Body.String(); answer.Code != http.StatusOK || !strings.Contains(page, ">\n"+text+"</textarea>") {
		t.Errorf("status %d, want 200 and the text in the form; page:\n%s", answer.Code, page)
	}
	test.wantFile("prefilter.yaml", testListsText)
}

func TestProfilePage_ForeignRequestIsRefused(t *testing.T) {
	test := newProfileTest(t)
	_, saveForm := test.preview(partWordLists, test.editForm(partWordLists, url.Values{"text": {"title_drop: [zorb]\n"}}))
	tests := []struct {
		name, method, path, host string
		header                   map[string]string
		wantStatus               int
	}{
		{"save from another site", http.MethodPost, "/profile/word-lists", testOwnHost, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"save from another origin, old browser", http.MethodPost, "/profile/word-lists", testOwnHost, map[string]string{"Origin": "https://evil.example.test"}, http.StatusForbidden},
		{"preview from another site", http.MethodPost, "/profile/word-lists/preview", testOwnHost, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"page under a foreign name", http.MethodGet, "/profile", "evil.example.test:8080", nil, http.StatusMisdirectedRequest},                                                                      // onlyAllowedHosts answers first
		{"save under a foreign name", http.MethodPost, "/profile/word-lists", "evil.example.test:8080", map[string]string{"Origin": "http://evil.example.test:8080"}, http.StatusMisdirectedRequest}, // onlyAllowedHosts answers first
		{"page under the IP address", http.MethodGet, "/profile", "100.64.0.7:8080", nil, http.StatusOK},
		{"page under an IPv6 address", http.MethodGet, "/profile", "[::1]:8080", nil, http.StatusOK},
		{"page under our name in capitals", http.MethodGet, "/profile", "JOBS.example.test:8080", nil, http.StatusOK},
		{"page under a name that ends like ours", http.MethodGet, "/profile", "evil" + testOwnHost, nil, http.StatusMisdirectedRequest},
		{"page under no name", http.MethodGet, "/profile", "", nil, http.StatusMisdirectedRequest},
		{"page under a short name", http.MethodGet, "/profile", "localhost:8080", nil, http.StatusOK},
		{"unknown part", http.MethodPost, "/profile/env", testOwnHost, nil, http.StatusNotFound},
		{"unknown part, preview", http.MethodPost, "/profile/.env/preview", testOwnHost, nil, http.StatusNotFound},
	}
	for _, foreign := range tests {
		t.Run(foreign.name, func(t *testing.T) {
			request := httptest.NewRequest(foreign.method, foreign.path, strings.NewReader(saveForm.Encode()))
			request.Host = foreign.host
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for name, value := range foreign.header {
				request.Header.Set(name, value)
			}
			answer := httptest.NewRecorder()
			test.handler.ServeHTTP(answer, request)
			if answer.Code != foreign.wantStatus {
				t.Errorf("status = %d, want %d", answer.Code, foreign.wantStatus)
			}
			if answer.Code != http.StatusOK && strings.Contains(answer.Body.String(), "recruiter") {
				t.Error("a refused answer holds the word lists")
			}
		})
	}
	test.wantFile("prefilter.yaml", testListsText)
}

func TestProfilePage_NeverShowsTheConfigOrTheSecrets(t *testing.T) {
	test := newProfileTest(t)
	test.write(".env", "ANTHROPIC_API_KEY=made-up-secret\n")
	page := test.get("/profile")
	preview, saveForm := test.preview(partAlertLine, test.editForm(partAlertLine, url.Values{"min_overall": {"7"}, "top_overall": {"8"}}))
	for _, hidden := range []string{"made-up-secret", "base_url"} {
		if strings.Contains(page, hidden) || strings.Contains(preview, hidden) || strings.Contains(saveForm.Encode(), hidden) {
			t.Errorf("a page shows %q", hidden)
		}
	}
	form := test.editForm(partWordLists, url.Values{"version": {"../../.env"}})
	if answer := test.post("/profile/word-lists/preview", form); answer.Code != http.StatusNotFound {
		t.Errorf("status = %d for the version ../../.env, want 404", answer.Code)
	}
}

// Missing or broken files: the page still opens, says so, and can repair the
// two that are edited as text.
func TestProfilePage_BrokenFilesAreShown(t *testing.T) {
	test := newProfileTest(t)
	test.write("prefilter.yaml", "title_drop: [oops\n")
	test.write("config.yaml", "notify: [\n")
	if err := os.Remove(filepath.Join(test.folder, "score-profile.md")); err != nil {
		t.Fatal(err)
	}

	page := test.get("/profile")
	for _, want := range []string{"the score profile is empty", "title_drop: [oops", "Fix config.yaml on the VM first"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not contain %q:\n%s", want, page)
		}
	}

	for part, text := range map[string]string{partScoreProfile: "I like GPUs.\n", partWordLists: testListsText} {
		_, saveForm := test.preview(part, test.editForm(part, url.Values{"text": {text}}))
		wantSaved(t, test.post("/profile/"+part, saveForm), part)
	}
	test.wantFile("score-profile.md", "I like GPUs.\n")
	test.wantFile("prefilter.yaml", testListsText)
}

// A page in a frame of another site could lead the owner's clicks to "Save".
func TestPages_CannotBeFramed(t *testing.T) {
	test := newProfileTest(t)
	for _, path := range []string{"/profile", "/companies"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Host = testOwnHost
		answer := httptest.NewRecorder()
		test.handler.ServeHTTP(answer, request)
		if got := answer.Header().Get("Content-Security-Policy"); answer.Code != http.StatusOK || got != "frame-ancestors 'none'" {
			t.Errorf("%s: status %d, Content-Security-Policy = %q", path, answer.Code, got)
		}
	}
}

func TestProfilePage_PreviewNamesTheJobs(t *testing.T) {
	test := newProfileTest(t)
	waiting := goodJob()
	waiting.title = "Zorb <Engineer>"
	jobID := addJob(t, test.db, waiting)
	liked := goodJob()
	liked.company, liked.title = "Sample Labs", "Zorb Lead"
	likedID := addJob(t, test.db, liked)
	if err := store.SaveFeedback(t.Context(), test.db, store.Feedback{JobID: likedID, Verdict: store.VerdictLike}, time.Now()); err != nil {
		t.Fatal(err)
	}

	form := test.editForm(partWordLists, url.Values{"text": {"title_drop: [recruiter, zorb]\nlocation:\n  keep: [freedonia]\n"}})
	page, _ := test.preview(partWordLists, form)

	likedAt := strings.Index(page, fmt.Sprintf(`<a href="/jobs/%d">Zorb Lead</a>`, likedID))
	waitingAt := strings.Index(page, fmt.Sprintf(`<a href="/jobs/%d">Zorb <Engineer></a>`, jobID))
	if likedAt < 0 || waitingAt < likedAt {
		t.Errorf("want the liked job first, then the other one; positions %d, %d", likedAt, waitingAt)
	}
	for _, want := range []string{"Would drop 2 jobs: 2 scored, 1 liked", "title: zorb", "👍 liked", "location.keep changed"} {
		if !strings.Contains(page, want) {
			t.Errorf("the preview does not contain %q:\n%s", want, page)
		}
	}
	answer := test.post("/profile/word-lists/preview", form)
	if strings.Contains(answer.Body.String(), "<Engineer>") {
		t.Error("a title from the board is not escaped")
	}
}

// The two columns "now" and "new", row by row. Every number differs, so a
// swapped one is seen.
func TestProfilePage_PreviewShowsTheNumbersOfTheAlertLine(t *testing.T) {
	test := newProfileTest(t)
	today := time.Now().UTC().Format(time.RFC3339)
	for n := range 14 { // 9, 5.5, 5.5, 7, then ten times 5
		job := goodJob()
		job.company = fmt.Sprintf("Company %d", n)
		overall := 5.0
		switch n {
		case 0:
			overall = 9
		case 1, 2:
			overall = 5.5
		case 3:
			overall = 7
		}
		score := scoreOf(t, goodAnswer(), overall)
		score.createdAt = today
		addScore(t, test.db, addJob(t, test.db, job), score)
	}

	page, _ := test.preview(partAlertLine, test.editForm(partAlertLine, url.Values{"min_overall": {"4"}, "top_overall": {"5.2"}}))

	wantTexts(t, page,
		"alert from (min_overall)</th><td>6</td><td>4</td>",
		"top fit from (top_overall)</th><td>8</td><td>5.2</td>",
		"alerts for the jobs of the last 7 days</th><td>2</td><td>14</td>",
		"top fits of them</th><td>1</td><td>4</td>",
		"waiting jobs that reach the line</th><td>2</td><td>14</td>",
		"sent by the next poll</th><td>2</td><td>10</td>",
		"at most 10 alerts (max_per_run)")
}

func TestProfilePage_PreviewShowsTheCost(t *testing.T) {
	test := newProfileTest(t)
	for _, company := range []string{"Company A", "Company B"} {
		job := goodJob()
		job.company = company
		mustExec(t, test.db, `UPDATE applications SET state = 'notified' WHERE job_id = ?`, addJob(t, test.db, job))
	}
	mustExec(t, test.db, `
		INSERT INTO score_calls (job_id, called_at, prompt_version, user_message, requested_model, effort, max_tokens,
		                         input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, duration_ms, is_debug)
		VALUES (1, '2026-12-12T00:00:00Z', 'v', 'm', 'claude-opus-5-5', 'low', 1, 5000, 0, 0, 1500, 1, 0)`)

	page, _ := test.preview(partScoreProfile, test.editForm(partScoreProfile, url.Values{"text": {"I like MPI.\n"}}))

	wantTexts(t, page, "2 open jobs had an alert", "about <strong>$0.10</strong> ($0.050 per job", "calls to claude-opus-5-5")
}

func TestProfilePage_PreviewNamesTheDroppedJobsItWouldKeep(t *testing.T) {
	test := newProfileTest(t)
	job := goodJob()
	job.title = "Zorb Recruiter"
	jobID := addJob(t, test.db, job)
	mustExec(t, test.db, `UPDATE applications SET state = 'filtered_out' WHERE job_id = ?`, jobID)

	page, _ := test.preview(partWordLists, test.editForm(partWordLists, url.Values{"text": {"title_drop: [sales]\n"}}))

	wantTexts(t, page, "Would drop 0 jobs", "Would keep 1 dropped job<", fmt.Sprintf(`<a href="/jobs/%d">Zorb Recruiter</a>`, jobID))
	wantNoTexts(t, page, "location.keep changed")
}

// An alerted job with progress has both marks; a very long list is cut, and
// the page says how many it leaves out.
func TestProfilePage_PreviewMarksTheJobsAndCutsALongList(t *testing.T) {
	test := newProfileTest(t)
	for n := range maxShownJobs + 2 {
		job := goodJob()
		job.company, job.title = fmt.Sprintf("Company %d", n), "Zorb Engineer"
		jobID := addJob(t, test.db, job)
		if n == 0 {
			mustExec(t, test.db, `UPDATE applications SET state = 'notified' WHERE job_id = ?`, jobID)
			mustExec(t, test.db, `INSERT INTO job_progress (job_id, progress, set_by) VALUES (?, 'applied', 'owner')`, jobID)
		}
	}

	page, _ := test.preview(partWordLists, test.editForm(partWordLists, url.Values{"text": {"title_drop: [recruiter, zorb]\n"}}))

	wantTexts(t, page, "Would drop 302 jobs: 301 scored, 1 alerted, 1 with progress",
		`<span class="tag">alerted</span>`, `<span class="tag">`+store.ProgressApplied.Label()+`</span>`, "2 more")
	if shown := strings.Count(page, `<a href="/jobs/`); shown != maxShownJobs {
		t.Errorf("the page names %d jobs, want %d", shown, maxShownJobs)
	}
}
