package match_test

// The golden set (golden_test.go), part 3: the message text. It is in
// package match_test because it needs package telegram, which imports match.

import (
	"fmt"
	"strings"
	"testing"

	"gogetjob/internal/match"
	"gogetjob/internal/telegram"
)

// TestGolden_Messages: the message of every golden alert names the score,
// the job and its link, each whole and on one line.
func TestGolden_Messages(t *testing.T) {
	alerts := match.GoldenAlerts(t)
	if len(alerts) == 0 {
		t.Fatal("no golden job gets an alert")
	}
	for _, alert := range alerts {
		message := telegram.FormatAlert(alert)
		for _, want := range []string{
			fmt.Sprintf("%.1f", alert.Overall), alert.Company, alert.Title, alert.Location, alert.Summary, alert.PostingURL,
		} {
			want = strings.Join(strings.Fields(want), " ") // the message puts each field on one line
			if want == "" || !strings.Contains(message, want) {
				t.Errorf("job %d: the message does not say %q:\n%s", alert.JobID, want, message)
			}
		}
	}
}
