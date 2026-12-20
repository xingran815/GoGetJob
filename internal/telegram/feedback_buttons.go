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

	wrongWorkAction   = tapAction{word: "wrong_work", label: "Wrong work", verdict: store.VerdictDislike, reason: "wrong work"}
	wrongLevelAction  = tapAction{word: "wrong_level", label: "Wrong level", verdict: store.VerdictDislike, reason: "wrong level"}
	wrongPlaceAction  = tapAction{word: "wrong_place", label: "Wrong place", verdict: store.VerdictDislike, reason: "wrong place"}
	otherReasonAction = tapAction{word: "other", label: "Other", verdict: store.VerdictDislike, reason: "other"}
)

// tapActions are all of them, for parseTapData.
var tapActions = []tapAction{likeAction, dislikeAction, wrongWorkAction, wrongLevelAction, wrongPlaceAction, otherReasonAction}

// errBrokenTapData means the data of a tap is not one that tapData makes.
var errBrokenTapData = errors.New("broken tap data")

// tapData is what Telegram hands back when he taps the button with this word
// about the job or the candidate id: "like:4812". At most 64 bytes.
func tapData(word string, id int64) string {
	return word + ":" + strconv.FormatInt(id, 10)
}

// splitTapData is the way back. Anything tapData does not make is
// errBrokenTapData.
func splitTapData(data string) (word string, id int64, err error) {
	word, idText, _ := strings.Cut(data, ":")
	id, err = strconv.ParseInt(idText, 10, 64)
	// The last check refuses other ways to write the id: "+4812", "04812".
	if err != nil || id <= 0 || data != tapData(word, id) {
		return "", 0, errBrokenTapData
	}
	return word, id, nil
}

// parseTapData reads the tap on a button of an alert: "wrong_level:4812" is a
// dislike of job 4812 with the reason "wrong level". Any other data is
// errBrokenTapData.
func parseTapData(data string) (store.Feedback, error) {
	word, jobID, err := splitTapData(data)
	if err != nil {
		return store.Feedback{}, err
	}
	for _, action := range tapActions {
		if word == action.word {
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
		row[i] = messageButton{Text: action.label, TapData: tapData(action.word, jobID)}
	}
	return row
}
