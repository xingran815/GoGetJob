package settings

import (
	"fmt"
	"strings"
	"testing"
)

// showChanges writes changed lines as "-2 old" and "+2 new".
func showChanges(changes []ChangedLine) string {
	var shown []string
	for _, change := range changes {
		sign := "-"
		if change.IsAdded {
			sign = "+"
		}
		shown = append(shown, fmt.Sprintf("%s%d %s", sign, change.Number, change.Text))
	}
	return strings.Join(shown, "|")
}

func TestDiffLines(t *testing.T) {
	tests := []struct {
		name, oldText, newText, want string
	}{
		{"same text", "a\nb\n", "a\nb\n", ""},
		{"only the last line break differs", "a\nb", "a\nb\n", ""},
		{"changed line", "a\nb\nc\n", "a\nx\nc\n", "-2 b|+2 x"},
		{"added line", "a\nc\n", "a\nb\nc\n", "+2 b"},
		{"removed line", "a\nb\nc\n", "a\nc\n", "-2 b"},
		{"two places, the middle stays", "a\nb\nc\nd\n", "x\nb\nc\ny\n", "-1 a|+1 x|-4 d|+4 y"},
		{"new file", "", "a\nb\n", "+1 a|+2 b"},
		{"emptied file", "a\n", "", "-1 a"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := showChanges(DiffLines(test.oldText, test.newText)); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

// Too long to compare: every line counts as changed, and it stays fast.
func TestDiffLines_VeryLongTexts(t *testing.T) {
	changes := DiffLines(strings.Repeat("a\n", 10_000)+"end 1\n", strings.Repeat("b\n", 10_000)+"end 2\n")
	if len(changes) != 20_002 {
		t.Errorf("%d changed lines, want 20002", len(changes))
	}
}
