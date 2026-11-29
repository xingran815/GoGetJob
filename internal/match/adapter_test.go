package match

// The one file of tests you edit. The tests call these two functions,
// never your code directly, so the names and types of your decide function,
// its input and its config are yours to choose.
//
// Replace each body with a call to your code, converting the arguments to
// your types. Until then every test fails with "not implemented".

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// testWords are word lists for the tests. TestDecide and TestStage use
// neutral test data, so tuning the real lists never breaks them;
// TestDecideGolden fills it from the private profile/prefilter.yaml.
type testWords struct {
	TypeDrop           []string // employment types to drop, e.g. "Temporary Mission"
	TitleDeny          []string // whole words or phrases; a match drops the job
	LocationKeep       []string // makes a location part good
	LocationRemoteOnly []string // makes a part bad, unless it also says "remote"
	LocationDeny       []string // makes a part bad, whatever else it names
	LocationCodes      []string // short codes (US states): weaker than keep words
}

// callDecide runs your decide function on one job with the word lists w.
func callDecide(c decideCase, w testWords) (keep bool, reason string) {
	_, _ = c, w
	return false, "not implemented"
}

// callStage runs your pre-filter stage once on db, with the word lists w
// and now as the run's clock (written to state_changed_at, UTC RFC 3339).
func callStage(ctx context.Context, db *sql.DB, w testWords, now time.Time) error {
	_, _, _, _ = ctx, db, w, now
	return errors.New("not implemented")
}
