package telegram

// Like and dislike below an alert (issue #73): what the buttons say and
// what a tap on one means. The rules and their tests are in taps_test.go.

import (
	"errors"
	"strconv"
	"strings"

	"gogetjob/internal/store"
)

// maxReasonLabelLength is the longest reason a button shows: own words from
// the job page can be long.
const maxReasonLabelLength = 30

// tapAction is one button that he can tap.
type tapAction struct {
	word    string // stands in the tap data. Old messages keep it for months: never change one, or give it a new meaning
	label   string // what the button says
	verdict string // the answer it saves (store.Feedback)
	reason  string // "" = none
}

var (
	likeAction    = tapAction{word: "like", label: "👍 Like", verdict: store.VerdictLike}
	dislikeAction = tapAction{word: "dislike", label: "👎 Not for me", verdict: store.VerdictDislike}

	wrongWorkAction   = tapAction{word: "wrong_work", label: "Wrong work", verdict: store.VerdictDislike, reason: store.ReasonWrongWork}
	wrongLevelAction  = tapAction{word: "wrong_level", label: "Wrong level", verdict: store.VerdictDislike, reason: store.ReasonWrongLevel}
	wrongPlaceAction  = tapAction{word: "wrong_place", label: "Wrong place", verdict: store.VerdictDislike, reason: store.ReasonWrongPlace}
	otherReasonAction = tapAction{word: "other", label: "Other", verdict: store.VerdictDislike, reason: store.ReasonOther}
)

// tapActions are all of them, for parseTapData.
var tapActions = []tapAction{likeAction, dislikeAction, wrongWorkAction, wrongLevelAction, wrongPlaceAction, otherReasonAction}

// errBrokenTapData means the data of a tap is not one that tapData makes.
var errBrokenTapData = errors.New("broken tap data")

// tapData is what Telegram hands back when he taps the button of action
// below the alert of job jobID: "like:4812". At most 64 bytes.
func tapData(action tapAction, jobID int64) string {
	return action.word + ":" + strconv.FormatInt(jobID, 10)
}

// parseTapData is the way back: "wrong_level:4812" is a dislike of job
// 4812 with the reason "wrong level". Anything tapData does not make is
// errBrokenTapData.
func parseTapData(data string) (store.Feedback, error) {
	word, idText, _ := strings.Cut(data, ":")
	jobID, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || jobID <= 0 {
		return store.Feedback{}, errBrokenTapData
	}
	for _, action := range tapActions {
		// The second check refuses other ways to write the id: "+4812", "04812".
		if word == action.word && data == tapData(action, jobID) {
			return store.Feedback{JobID: jobID, Verdict: action.verdict, Reason: action.reason}, nil
		}
	}
	return store.Feedback{}, errBrokenTapData
}

// feedbackRows are the rows of like and dislike below the alert of job
// jobID. They show newest, its answer that counts (nil = none yet), and let
// him change his mind:
//
//	no answer yet         [ 👍 Like ] [ 👎 Not for me ]
//	like                  [ 👍 Liked ] [ 👎 Not for me ]
//	dislike               [ 👍 Like ] [ 👎 Not for me ✓ ]
//	                      [ Wrong work ] [ Wrong level ]
//	                      [ Wrong place ] [ Other ]
//	dislike and a reason  [ 👍 Like ] [ 👎 wrong level ]
func feedbackRows(jobID int64, newest *store.Feedback) [][]messageButton {
	like, dislike := likeAction, dislikeAction
	var reasonRows [][]messageButton
	switch {
	case newest == nil:
	case newest.Verdict == store.VerdictLike:
		like.label = "👍 Liked"
	case newest.Reason != "":
		dislike.label = "👎 " + toShortLine(newest.Reason, maxReasonLabelLength)
	default:
		dislike.label += " ✓"
		reasonRows = [][]messageButton{
			tapButtons(jobID, wrongWorkAction, wrongLevelAction),
			tapButtons(jobID, wrongPlaceAction, otherReasonAction),
		}
	}
	return append([][]messageButton{tapButtons(jobID, like, dislike)}, reasonRows...)
}

// tapButtons is one row of buttons for job jobID.
func tapButtons(jobID int64, actions ...tapAction) []messageButton {
	row := make([]messageButton, len(actions))
	for i, action := range actions {
		row[i] = messageButton{Text: action.label, TapData: tapData(action, jobID)}
	}
	return row
}
