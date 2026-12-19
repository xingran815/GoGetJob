package web

// The page that changes the owner's wishes (issue #76): GET /profile. Three
// parts, each with the same steps:
//
//	edit ──▶ POST /profile/{part}/preview ──▶ POST /profile/{part} (save)
//	 ▲                    │
//	 └── POST /profile/{part}/edit: change the text again
//
// The preview and the save are in profile_preview.go. The rules and their
// tests are in profile_page_test.go.

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/settings"
)

// Names of the three parts: in the addresses, and the headings' ids.
const (
	partScoreProfile = "score-profile"
	partWordLists    = "word-lists"
	partAlertLine    = "alert-line"
)

// maxProfileFormBytes is the limit of one form. A text grows up to three
// times on its way, because the browser writes "\n" as "%0D%0A".
const maxProfileFormBytes = 1 << 20

// partTitles are the headings, in the order of the page.
var partTitles = []struct{ part, title string }{
	{partScoreProfile, "Scoring profile"},
	{partWordLists, "Word lists"},
	{partAlertLine, "Alert line"},
}

var profileTemplate = parsePage("profile.html")

// ProfileFiles is what the page /profile changes, and the readers of the
// poll: the page refuses what would stop the poll.
type ProfileFiles struct {
	ScoreProfile   *settings.File
	WordLists      *settings.File
	Config         *settings.File // config.yaml: only the alert line is shown and changed
	ParseWordLists func(text string) (match.PrefilterConfig, error)
	ParseNotify    func(configText string) (match.NotifyConfig, error) // out of the text of config.yaml
	OwnHostName    string                                              // the host of notify.base_url; "" = not set
}

// file returns the file of a part; nil = there is no such part.
func (files ProfileFiles) file(part string) *settings.File {
	switch part {
	case partScoreProfile:
		return files.ScoreProfile
	case partWordLists:
		return files.WordLists
	case partAlertLine:
		return files.Config
	}
	return nil
}

// profileDraft is an edit that is not saved yet, as the forms send it.
type profileDraft struct {
	Part       string
	EditedFrom string // fingerprint of the file the edit started from
	Text       string // the whole new text; "" for the alert line
	MinOverall string // of the alert line, as typed
	TopOverall string
}

// IsAlertLine reports whether the draft holds two numbers instead of a text.
func (draft profileDraft) IsAlertLine() bool { return draft.Part == partAlertLine }

// Title is the heading of the draft's part.
func (draft profileDraft) Title() string {
	for _, known := range partTitles {
		if known.part == draft.Part {
			return known.title
		}
	}
	return ""
}

// profilePage is what templates/profile.html shows.
type profilePage struct {
	Message string // why an edit was refused; "" = it was not
	Parts   []profilePart
}

// profilePart is one part with its form.
type profilePart struct {
	profileDraft
	Path     string
	Problem  string // what is wrong with the file as it is now; "" = nothing
	IsSaved  bool   // the save just worked
	Versions []profileVersion
}

// profileVersion is one old version of a file.
type profileVersion struct {
	Name       string
	ReplacedAt string // as stored times are, for showTime
}

// profileHandler answers every address of the page.
type profileHandler struct {
	db      *sql.DB
	files   ProfileFiles
	sealKey []byte // proves that a text was previewed (sealOf); new at every start
}

// newProfileHandler returns the handler of /profile and the addresses below.
func newProfileHandler(db *sql.DB, files ProfileFiles) http.Handler {
	handler := profileHandler{db: db, files: files, sealKey: []byte(rand.Text())}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /profile", handler.showPage)
	mux.HandleFunc("POST /profile/{part}/preview", handler.preview)
	mux.HandleFunc("POST /profile/{part}/edit", handler.editAgain)
	mux.HandleFunc("POST /profile/{part}", handler.save)
	return onlyForOwnHosts(files.OwnHostName, mux)
}

// showPage answers GET /profile. ?saved=<part> says that a save worked.
func (handler profileHandler) showPage(w http.ResponseWriter, r *http.Request) {
	page, err := handler.loadPage()
	if err != nil {
		answerServerError(w, err)
		return
	}
	for i := range page.Parts {
		page.Parts[i].IsSaved = page.Parts[i].Part == r.URL.Query().Get("saved")
	}
	renderPage(w, profileTemplate, page)
}

// editAgain answers with the page and the text of a preview in its form.
func (handler profileHandler) editAgain(w http.ResponseWriter, r *http.Request) {
	if draft, ok := handler.readDraft(w, r); ok {
		handler.answerWithDraft(w, http.StatusOK, draft, "")
	}
}

// answerWithDraft answers with the page: the form of the draft's part holds
// the draft, so that no text is lost, and message says why.
func (handler profileHandler) answerWithDraft(w http.ResponseWriter, status int, draft profileDraft, message string) {
	page, err := handler.loadPage()
	if err != nil {
		answerServerError(w, err)
		return
	}
	page.Message = message
	for i := range page.Parts {
		if page.Parts[i].Part == draft.Part {
			page.Parts[i].profileDraft = draft
		}
	}
	renderPageWithStatus(w, status, profileTemplate, page)
}

// loadPage reads the three files and their old versions.
func (handler profileHandler) loadPage() (profilePage, error) {
	var page profilePage
	for _, known := range partTitles {
		file := handler.files.file(known.part)
		content, err := file.Read()
		if err != nil {
			return profilePage{}, err
		}
		versionNames, err := file.Versions()
		if err != nil {
			return profilePage{}, err
		}
		view := profilePart{Path: file.Path()}
		view.profileDraft, err = handler.draftOf(known.part, content.Text)
		if err != nil {
			view.Problem = err.Error()
		}
		view.EditedFrom = content.Fingerprint
		for _, name := range versionNames {
			replacedAt, _ := settings.VersionTime(name) // Versions returns only names with a time
			view.Versions = append(view.Versions, profileVersion{Name: name, ReplacedAt: replacedAt.Format(time.RFC3339)})
		}
		page.Parts = append(page.Parts, view)
	}
	return page, nil
}

// draftOf returns what the form of part shows for a file with this text. The
// error says what is wrong with the text; a text can be shown all the same,
// but a config.yaml that cannot be read has no alert line.
func (handler profileHandler) draftOf(part, fileText string) (profileDraft, error) {
	draft := profileDraft{Part: part, Text: fileText}
	switch part {
	case partScoreProfile:
		return draft, match.CheckScoreProfile(fileText)
	case partWordLists:
		_, err := handler.files.ParseWordLists(fileText)
		return draft, err
	}
	draft.Text = ""
	cfg, err := handler.files.ParseNotify(fileText)
	if err != nil {
		return draft, err
	}
	draft.MinOverall, draft.TopOverall = formatOverall(cfg.MinOverall), formatOverall(cfg.TopOverall)
	return draft, nil
}

// readDraft reads the form. When ok is false it has answered: 404 for an
// unknown part, 400 for a form that cannot be read.
func (handler profileHandler) readDraft(w http.ResponseWriter, r *http.Request) (draft profileDraft, ok bool) {
	part := r.PathValue("part")
	if handler.files.file(part) == nil {
		http.NotFound(w, r)
		return profileDraft{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProfileFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("the form cannot be read, or it is larger than %d KB", maxProfileFormBytes>>10), http.StatusBadRequest)
		return profileDraft{}, false
	}
	return profileDraft{
		Part:       part,
		EditedFrom: r.PostForm.Get("edited_from"),
		// A browser sends every line break as "\r\n".
		Text:       strings.ReplaceAll(r.PostForm.Get("text"), "\r\n", "\n"),
		MinOverall: strings.TrimSpace(r.PostForm.Get("min_overall")),
		TopOverall: strings.TrimSpace(r.PostForm.Get("top_overall")),
	}, true
}

// formatOverall writes a threshold as short as it can be read back: 6.5.
func formatOverall(overall float64) string {
	return strconv.FormatFloat(overall, 'f', -1, 64)
}
