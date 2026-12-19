package web

// Preview and save of the page /profile (issue #76). A save needs the seal of
// its preview, so nothing is saved that was not previewed.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gogetjob/internal/match"
	"gogetjob/internal/settings"
)

// maxShownJobs is how many jobs one list of the preview names. The jobs that
// matter come first, so a cut leaves them out last.
const maxShownJobs = 300

// Messages of a refused edit.
const (
	messageFileChanged = "Not saved: the file changed after you opened it, in another tab or on the VM. Your text is still in the form. " +
		"Preview it again: the preview then also shows what it would undo."
	messageNoPreview = "Not saved: this text has no preview yet, or gogetjob serve was restarted. Preview it again."
	messageNoChange  = "Nothing to preview: this is what the file holds already."
)

var previewTemplate = parsePage("profile_preview.html")

// profilePreview is what templates/profile_preview.html shows. Of the last
// three fields only the one of the draft's part is set.
type profilePreview struct {
	profileDraft
	Seal      string // proves to save that this draft was previewed
	Changes   []settings.ChangedLine
	Cost      *match.RescoreCost
	WordLists *wordListsPreview
	AlertLine *alertLinePreview
}

// wordListsPreview is the effect of new word lists.
type wordListsPreview struct {
	Dropped             previewedJobs
	Kept                previewedJobs
	DroppedByOld        int
	NewJobs             int
	IsKeepPlacesChanged bool // location.keep: Workday boards are read by these countries
}

// previewedJobs is one list of jobs, cut at maxShownJobs.
type previewedJobs struct {
	Jobs     []match.PreviewedJob
	Total    int
	Summary  string // "12 waiting, 1 alerted"
	NotShown int
}

// alertLinePreview compares the line in the file with the new one.
type alertLinePreview struct {
	OldLine, NewLine settings.AlertLine
	Old, New         match.AlertLinePreview
	MaxPerRun        int
}

// preview answers POST /profile/{part}/preview. With the field version it
// previews that old version instead of the text in the form. It saves nothing.
func (handler profileHandler) preview(w http.ResponseWriter, r *http.Request) {
	draft, ok := handler.readDraft(w, r)
	if !ok {
		return
	}
	if versionName := r.PostForm.Get("version"); versionName != "" {
		versionText, err := handler.files.file(draft.Part).ReadVersion(versionName)
		if errors.Is(err, settings.ErrUnknownVersion) {
			http.Error(w, "this old version is gone: only the last 20 are kept", http.StatusNotFound)
			return
		}
		if err != nil {
			answerServerError(w, err)
			return
		}
		editedFrom := draft.EditedFrom
		draft, err = handler.draftOf(draft.Part, versionText)
		draft.EditedFrom = editedFrom
		if err != nil {
			handler.answerWithDraft(w, http.StatusBadRequest, draft, "This old version cannot be used: "+err.Error())
			return
		}
	}

	current, newText, ok := handler.checkDraft(w, draft)
	if !ok {
		return
	}
	if newText == current.Text {
		handler.answerWithDraft(w, http.StatusBadRequest, draft, messageNoChange)
		return
	}
	preview, err := handler.buildPreview(r.Context(), draft, current.Text, newText, time.Now())
	if err != nil {
		answerServerError(w, err)
		return
	}
	renderPage(w, previewTemplate, preview)
}

// save answers POST /profile/{part}: it saves a previewed draft and goes back
// to the page (303). A second click finds the text saved already and looks
// like the first one.
func (handler profileHandler) save(w http.ResponseWriter, r *http.Request) {
	draft, ok := handler.readDraft(w, r)
	if !ok {
		return
	}
	current, newText, ok := handler.checkDraft(w, draft)
	if !ok {
		return
	}
	if newText != current.Text {
		if !hmac.Equal([]byte(r.PostForm.Get("seal")), []byte(handler.sealOf(draft, newText))) {
			handler.answerWithDraft(w, http.StatusConflict, draft, messageNoPreview)
			return
		}
		err := handler.files.file(draft.Part).Save(newText, draft.EditedFrom, time.Now())
		if errors.Is(err, settings.ErrChangedMeanwhile) {
			handler.answerFileChanged(w, draft)
			return
		}
		if err != nil {
			answerServerError(w, err)
			return
		}
	}
	http.Redirect(w, r, fmt.Sprintf("/profile?saved=%s#%s", draft.Part, draft.Part), http.StatusSeeOther)
}

// checkDraft returns the file as it is now and the text that a save of the
// draft would write. When ok is false it has answered: 400 for a draft that
// the poll would refuse, 409 for a file that changed since the edit began.
func (handler profileHandler) checkDraft(w http.ResponseWriter, draft profileDraft) (current settings.Content, newText string, ok bool) {
	current, err := handler.files.file(draft.Part).Read()
	if err != nil {
		answerServerError(w, err)
		return current, "", false
	}
	newText, err = handler.newFileText(draft, current.Text)
	if err != nil {
		handler.answerWithDraft(w, http.StatusBadRequest, draft, "Not saved: "+err.Error())
		return current, "", false
	}
	if current.Fingerprint != draft.EditedFrom && newText != current.Text {
		handler.answerFileChanged(w, draft)
		return current, "", false
	}
	return current, newText, true
}

// answerFileChanged answers 409. The form then starts from the file as it is
// now: the next preview compares with it.
func (handler profileHandler) answerFileChanged(w http.ResponseWriter, draft profileDraft) {
	current, err := handler.files.file(draft.Part).Read()
	if err != nil {
		answerServerError(w, err)
		return
	}
	draft.EditedFrom = current.Fingerprint
	handler.answerWithDraft(w, http.StatusConflict, draft, messageFileChanged)
}

// newFileText returns the whole text of the file after a save of the draft.
// An error says what the poll would refuse.
func (handler profileHandler) newFileText(draft profileDraft, currentText string) (string, error) {
	if !draft.IsAlertLine() {
		newText := strings.ReplaceAll(draft.Text, "\r\n", "\n")
		if strings.Contains(currentText, "\r\n") { // the file keeps its kind of line break
			newText = strings.ReplaceAll(newText, "\n", "\r\n")
		}
		_, err := handler.draftOf(draft.Part, newText)
		return newText, err
	}
	newLine, err := parseAlertLine(draft)
	if err != nil {
		return "", err
	}
	currentCfg, err := handler.files.ParseNotify(currentText)
	if err != nil {
		return "", err
	}
	newText, err := settings.SetAlertLine(currentText, alertLineOf(currentCfg), newLine)
	if err != nil {
		return "", err
	}
	newCfg, err := handler.files.ParseNotify(newText)
	if err == nil && alertLineOf(newCfg) != newLine {
		err = errors.New("config.yaml does not hold the new line after the change: change it by hand")
	}
	return newText, err
}

// parseAlertLine reads the two numbers of the form. ParseNotify checks their
// range.
func parseAlertLine(draft profileDraft) (line settings.AlertLine, err error) {
	for _, field := range []struct {
		name, text string
		into       *float64
	}{
		{"notify.min_overall", draft.MinOverall, &line.MinOverall},
		{"notify.top_overall", draft.TopOverall, &line.TopOverall},
	} {
		// "6,5" is how many people type it.
		*field.into, err = strconv.ParseFloat(strings.Replace(field.text, ",", ".", 1), 64)
		if err != nil {
			return line, fmt.Errorf("%s: %q is not a number like 6.5", field.name, field.text)
		}
	}
	return line, nil
}

// alertLineOf returns the two thresholds of cfg.
func alertLineOf(cfg match.NotifyConfig) settings.AlertLine {
	return settings.AlertLine{MinOverall: cfg.MinOverall, TopOverall: cfg.TopOverall}
}

// sealOf signs the part, the file the edit started from and the text to save.
// Only this process can make a seal.
func (handler profileHandler) sealOf(draft profileDraft, newText string) string {
	mac := hmac.New(sha256.New, handler.sealKey)
	fmt.Fprintf(mac, "%q %q %q", draft.Part, draft.EditedFrom, newText)
	return hex.EncodeToString(mac.Sum(nil))
}

// buildPreview says what a save of the draft would change.
func (handler profileHandler) buildPreview(ctx context.Context, draft profileDraft, currentText, newText string, now time.Time) (profilePreview, error) {
	preview := profilePreview{
		profileDraft: draft,
		Seal:         handler.sealOf(draft, newText),
		Changes:      settings.DiffLines(currentText, newText),
	}
	var err error
	switch draft.Part {
	case partScoreProfile:
		var cost match.RescoreCost
		cost, err = match.EstimateRescoreCost(ctx, handler.db)
		preview.Cost = &cost
	case partWordLists:
		preview.WordLists, err = handler.previewWordLists(ctx, currentText, newText)
	case partAlertLine:
		preview.AlertLine, err = handler.previewAlertLine(ctx, currentText, newText, now)
	}
	return preview, err
}

// previewWordLists compares the lists in two file texts. A current file that
// is missing or broken counts as empty lists, which drop nothing.
func (handler profileHandler) previewWordLists(ctx context.Context, currentText, newText string) (*wordListsPreview, error) {
	newLists, err := handler.files.ParseWordLists(newText)
	if err != nil {
		return nil, err
	}
	oldLists, err := handler.files.ParseWordLists(currentText)
	if err != nil {
		oldLists = match.PrefilterConfig{}
	}
	preview, err := match.PreviewWordLists(ctx, handler.db, oldLists, newLists)
	if err != nil {
		return nil, err
	}
	return &wordListsPreview{
		Dropped:             listPreviewedJobs(preview.Dropped),
		Kept:                listPreviewedJobs(preview.Kept),
		DroppedByOld:        preview.DroppedByOld,
		NewJobs:             preview.NewJobs,
		IsKeepPlacesChanged: !slices.Equal(oldLists.Location.Keep, newLists.Location.Keep),
	}, nil
}

// previewAlertLine compares the alert lines in two texts of config.yaml.
func (handler profileHandler) previewAlertLine(ctx context.Context, currentText, newText string, now time.Time) (*alertLinePreview, error) {
	oldCfg, err := handler.files.ParseNotify(currentText)
	if err != nil {
		return nil, err
	}
	newCfg, err := handler.files.ParseNotify(newText)
	if err != nil {
		return nil, err
	}
	preview := &alertLinePreview{OldLine: alertLineOf(oldCfg), NewLine: alertLineOf(newCfg), MaxPerRun: newCfg.MaxPerRun}
	if preview.Old, err = match.PreviewAlertLine(ctx, handler.db, oldCfg, now); err != nil {
		return nil, err
	}
	if preview.New, err = match.PreviewAlertLine(ctx, handler.db, newCfg, now); err != nil {
		return nil, err
	}
	return preview, nil
}

// listPreviewedJobs cuts jobs at maxShownJobs and counts them by what
// happened to them so far.
func listPreviewedJobs(jobs []match.PreviewedJob) previewedJobs {
	counts := map[string]int{}
	for _, job := range jobs {
		switch {
		case job.IsAlerted():
			counts["alerted"]++
		case job.IsScored():
			counts["scored"]++
		case job.IsDropped():
			counts["dropped so far"]++
		default:
			counts["waiting"]++
		}
		if job.IsLiked {
			counts["liked"]++
		}
		if job.HasProgress() {
			counts["with progress"]++
		}
	}
	var summary []string
	for _, label := range []string{"waiting", "scored", "alerted", "dropped so far", "liked", "with progress"} {
		if counts[label] > 0 {
			summary = append(summary, fmt.Sprintf("%d %s", counts[label], label))
		}
	}
	shown := jobs[:min(len(jobs), maxShownJobs)]
	return previewedJobs{Jobs: shown, Total: len(jobs), Summary: strings.Join(summary, ", "), NotShown: len(jobs) - len(shown)}
}
