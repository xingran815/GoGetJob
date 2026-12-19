package match

// Rules of a saved score read back for the job page (issue #42):
//
//	the cap reasons come from the rules computeOverall uses (#63)
//	a red flag whose quote is not in the job text is kept, marked, and caps nothing
//	an answer that cannot be read in full is an error, never half a score
//
// All data here is made up.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const savedScoreJobText = "You run GPU clusters.\nUnpaid weekend work is expected."

// savedScoreAnswer is a good answer: not capped, no red flag.
func savedScoreAnswer() JobScore {
	return JobScore{
		Categories: ScoreCategories{
			TechFit:      CriterionScore{Score: 9, Evidence: []string{"You run GPU clusters."}, Reason: "He runs GPU clusters today."},
			RoleFit:      CriterionScore{Score: 8, Reason: "It is the work he wants."},
			SeniorityFit: CriterionScore{Score: 7, Reason: "The level is about right."},
			LocationFit:  CriterionScore{Score: 6, Reason: "The place is fine for him."},
		},
		RedFlags:        []RedFlag{},
		LocationVerdict: locationEligible,
		EmploymentType:  "full_time",
	}
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestReadSavedScore_CapReasons(t *testing.T) {
	honest, invented := "Unpaid weekend work is expected.", "You must sleep in the office."
	tests := []struct {
		name   string
		change func(answer *JobScore)
		want   []string
	}{
		{"a good job has none", func(*JobScore) {}, nil},
		{"location verdict not_eligible", func(answer *JobScore) { answer.LocationVerdict = locationNotEligible },
			[]string{"location verdict is not_eligible"}},
		{"seniority_fit 2", func(answer *JobScore) { answer.Categories.SeniorityFit.Score = 2 },
			[]string{"seniority fit is 2 (2 or less rules a job out)"}},
		{"seniority_fit 3 is no reason", func(answer *JobScore) { answer.Categories.SeniorityFit.Score = 3 }, nil},
		{"a deal-breaker with an honest quote", func(answer *JobScore) {
			answer.RedFlags = []RedFlag{{Flag: "unpaid work", Evidence: honest, IsDealBreaker: true}}
		}, []string{"deal-breaker: unpaid work"}},
		{"a deal-breaker with an invented quote is no reason", func(answer *JobScore) {
			answer.RedFlags = []RedFlag{{Flag: "office sleep", Evidence: invented, IsDealBreaker: true}}
		}, nil},
		{"a red flag that is no deal-breaker is no reason", func(answer *JobScore) {
			answer.RedFlags = []RedFlag{{Flag: "unpaid work", Evidence: honest}}
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer := savedScoreAnswer()
			tt.change(&answer)

			saved, err := ReadSavedScore(toJSON(t, answer.Categories), toJSON(t, answer), savedScoreJobText)

			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(saved.CapReasons, tt.want) {
				t.Errorf("cap reasons = %q, want %q", saved.CapReasons, tt.want)
			}
		})
	}
}

func TestReadSavedScore_KeepsAndMarksARedFlagWithAnInventedQuote(t *testing.T) {
	answer := savedScoreAnswer()
	answer.RedFlags = []RedFlag{
		{Flag: "unpaid work", Evidence: "clusters. Unpaid weekend work"}, // across the line break
		{Flag: "office sleep", Evidence: "You must sleep in the office."},
	}

	saved, err := ReadSavedScore(toJSON(t, answer.Categories), toJSON(t, answer), savedScoreJobText)

	if err != nil {
		t.Fatal(err)
	}
	want := []SavedRedFlag{{answer.RedFlags[0], true}, {answer.RedFlags[1], false}}
	if !slices.Equal(saved.RedFlags, want) {
		t.Errorf("red flags = %+v, want %+v", saved.RedFlags, want)
	}
}

func TestReadSavedScore_CategoriesAreTheCheckedOnes(t *testing.T) {
	answer := savedScoreAnswer()
	checkedCategories := toJSON(t, answer.Categories)
	answer.Categories.TechFit.Evidence = append(answer.Categories.TechFit.Evidence, "an invented quote")

	saved, err := ReadSavedScore(checkedCategories, toJSON(t, answer), savedScoreJobText)

	if err != nil {
		t.Fatal(err)
	}
	if got := saved.Categories.TechFit.Evidence; !slices.Equal(got, []string{"You run GPU clusters."}) {
		t.Errorf("tech_fit quotes = %q, want only the checked one", got)
	}
}

func TestReadSavedScore_AnswerThatCannotBeReadInFullIsAnError(t *testing.T) {
	answer := savedScoreAnswer()
	otherScores := answer.Categories
	otherScores.TechFit.Score = 1
	goodCategories, goodAnswer := toJSON(t, answer.Categories), toJSON(t, answer)
	tests := []struct {
		name                       string
		categoriesJSON, resultJSON string
		wantErr                    string
	}{
		{"no answer (NULL)", goodCategories, "", "result_json"},
		{"cut-off answer", goodCategories, goodAnswer[:50], "result_json"},
		{"another JSON value", goodCategories, "null", "result_json"},
		{"no red_flags key", goodCategories, strings.Replace(goodAnswer, "red_flags", "flags", 1), "red_flags"},
		{"no location_verdict key", goodCategories, strings.Replace(goodAnswer, "location_verdict", "verdict", 1), "location_verdict"},
		{"broken categories", "{", goodAnswer, "scores.categories"},
		{"categories of another answer", toJSON(t, otherScores), goodAnswer, "different scores"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadSavedScore(tt.categoriesJSON, tt.resultJSON, savedScoreJobText)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
