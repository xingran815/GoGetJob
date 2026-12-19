package match

// A saved score read back for the job page of the web UI (issue #42). The
// rules and their tests are in saved_score_test.go.

import (
	"encoding/json"
	"errors"
	"fmt"
)

// SavedScore is what one scores row says about a job beyond its plain
// columns: the checked categories, the rest of the model's answer, and the
// rules of #63 asked again.
type SavedScore struct {
	Categories      ScoreCategories // scores.categories: without the quotes the model invented
	RedFlags        []SavedRedFlag  // every red flag of result_json, also those the scoring ignored
	LocationVerdict string          // "eligible", "unclear" or "not_eligible"
	EmploymentType  string          // the scorer's, e.g. "full_time"; not jobs.employment_type
	CapReasons      []string        // why overall may be at most MaxOverall; none = no cap
	MaxOverall      float64         // the cap: ruledOutMaxOverall
}

// SavedRedFlag is one red flag as the model sent it.
type SavedRedFlag struct {
	RedFlag
	IsQuoteFound bool // the quote stands in the job text; false = the flag caps nothing
}

// ReadSavedScore reads scores.categories and scores.result_json of one row.
// jobText is jobs.description: each red flag's quote is looked up in it.
//
// An answer that is missing (a NULL result_json read as ""), does not
// decode, or does not belong to categoriesJSON is an error: shown in part,
// it could hide a red flag or a cap.
func ReadSavedScore(categoriesJSON, resultJSON, jobText string) (SavedScore, error) {
	answer, err := decodeJobScore(resultJSON)
	if err != nil {
		return SavedScore{}, fmt.Errorf("scores.result_json: %w", err)
	}
	if answer.LocationVerdict == "" || answer.RedFlags == nil {
		return SavedScore{}, errors.New("scores.result_json: location_verdict or red_flags is missing")
	}
	var categories ScoreCategories
	if err := json.Unmarshal([]byte(categoriesJSON), &categories); err != nil {
		return SavedScore{}, fmt.Errorf("scores.categories: %w", err)
	}
	// saveScore writes both from one answer: only quotes may differ.
	if !haveSameScores(categories, answer.Categories) {
		return SavedScore{}, errors.New("scores.categories and scores.result_json hold different scores")
	}

	redFlags := make([]SavedRedFlag, 0, len(answer.RedFlags))
	for _, flag := range answer.RedFlags {
		_, invented := keepFoundQuotes([]string{flag.Evidence}, jobText)
		redFlags = append(redFlags, SavedRedFlag{RedFlag: flag, IsQuoteFound: invented == 0})
	}
	answer.RedFlags, _ = keepFoundRedFlags(answer.RedFlags, jobText) // as before computeOverall

	return SavedScore{
		Categories:      categories,
		RedFlags:        redFlags,
		LocationVerdict: answer.LocationVerdict,
		EmploymentType:  answer.EmploymentType,
		CapReasons:      ruledOutReasons(answer),
		MaxOverall:      ruledOutMaxOverall,
	}, nil
}

// haveSameScores reports whether a and b hold the same four scores.
func haveSameScores(a, b ScoreCategories) bool {
	return a.TechFit.Score == b.TechFit.Score &&
		a.RoleFit.Score == b.RoleFit.Score &&
		a.SeniorityFit.Score == b.SeniorityFit.Score &&
		a.LocationFit.Score == b.LocationFit.Score
}
