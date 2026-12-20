package store

// The candidates (issue #97): every job board the discovery has seen. The
// statuses and columns are explained in migrations/015_candidates.sql,
// 016_candidate_added_at.sql and 017_stopped_at_jd_limit.sql; the rules and
// their tests are in candidates_test.go.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// CandidateStatus is how far a candidate is, as the database stores it.
type CandidateStatus string

const (
	CandidateNew         CandidateStatus = "new"         // not vetted yet
	CandidateApproved    CandidateStatus = "approved"    // by a vet or by the owner; waits to be added
	CandidateAsk         CandidateStatus = "ask"         // few passes: the owner decides
	CandidateSkipped     CandidateStatus = "skipped"     // the owner does not want it
	CandidateNoMatch     CandidateStatus = "no_match"    // no pass; vetted again after VetRules.RevetAfter
	CandidateIncomplete  CandidateStatus = "incomplete"  // the vet did not finish; again after VetRules.RetryAfter
	CandidateAdded       CandidateStatus = "added"       // it is in the company list
	CandidateUnsupported CandidateStatus = "unsupported" // no client for its ATS
)

// Candidate is one row of the candidates table. A time is UTC RFC 3339,
// "" = not yet.
type Candidate struct {
	ID        int64
	ATS       string // one of KnownATS; any system when Status is CandidateUnsupported
	Slug      string
	Name      string // "" = not known
	Website   string // the address it was found through; "" = none
	Source    string // where it was found: "file:boards.txt", "manual"
	Status    CandidateStatus
	Passes    int          // of the last vet, as the next four
	JobsSeen  int          // jobs in the list of the board (see VetResult)
	JDsRead   int          // job descriptions read
	Examples  []VetExample // up to maxVetExamples passing jobs
	VetError  string       // what went wrong in it; "" = nothing
	FoundAt   string       // when it was added to the table
	VettedAt  string       // when the last vet was saved
	NextVetAt string       // no vet before this time
	DecidedAt string       // when the owner decided, else when the board was added
	AskedAt   string       // when the owner was asked
	CompanyID int64        // the companies row of an added board; 0 = none
	AddedAt   string       // when AddApprovedCandidate added it; "" also for a board that was a company already

	IsStoppedAtJDLimit bool // the last vet left jobs unread (see VetResult)
}

// VetExample is one passing job. The json names are stored in the database.
type VetExample struct {
	Title    string `json:"title"`
	Location string `json:"location"`
}

// maxVetExamples is how many passing jobs a row keeps.
const maxVetExamples = 3

var (
	// ErrUnknownCandidate means no candidate has the given id.
	ErrUnknownCandidate = errors.New("unknown candidate")
	// ErrCandidateRefused means the status of the candidate does not allow
	// the change; the error's text names it. Nothing was saved.
	ErrCandidateRefused = errors.New("candidate change refused")
)

// NewCandidate is a board to add to the candidates.
type NewCandidate struct {
	ATS           string
	Slug          string
	Name          string // "" = not known
	Website       string // the address it was found through; "" = none
	Source        string // "file:boards.txt", "manual"
	IsUnsupported bool   // the tool has no client for ATS, which may then be any text
}

// AddCandidateAnswer says what AddCandidate did.
type AddCandidateAnswer string

const (
	NewlyInserted    AddCandidateAnswer = "inserted"
	AlreadyCompany   AddCandidateAnswer = "already a company" // also when it is a candidate too
	AlreadyCandidate AddCandidateAnswer = "already a candidate"
)

// AddCandidate adds a board found at now, unless companies or candidates
// has its (ats, slug) already: then nothing changes, and the answer says
// which. An ats not in KnownATS is ErrUnknownATS, except with IsUnsupported.
// The caller checks the form of the slug first (board.CheckSlug).
func AddCandidate(ctx context.Context, db *sql.DB, board NewCandidate, now time.Time) (AddCandidateAnswer, error) {
	status := CandidateNew
	if board.IsUnsupported {
		status = CandidateUnsupported
	} else if !slices.Contains(knownATS, board.ATS) {
		return "", fmt.Errorf("add candidate %q/%q: %w %q (want %s)",
			board.ATS, board.Slug, ErrUnknownATS, board.ATS, strings.Join(knownATS, ", "))
	}
	// One statement, so no other process can add the board in between.
	inserted, err := changedRows(db.ExecContext(ctx, `
		INSERT INTO candidates (ats, slug, name, website, source, status, found_at)
		SELECT ?1, ?2, NULLIF(?3, ''), NULLIF(?4, ''), ?5, ?6, ?7
		WHERE NOT EXISTS (SELECT 1 FROM companies WHERE ats = ?1 AND ats_slug = ?2)
		ON CONFLICT (ats, slug) DO NOTHING`,
		board.ATS, board.Slug, board.Name, board.Website, board.Source, status, utcText(now)))
	if err != nil {
		return "", fmt.Errorf("add candidate %q/%q: %w", board.ATS, board.Slug, err)
	}
	if inserted > 0 {
		return NewlyInserted, nil
	}
	company, err := FindCompany(ctx, db, board.ATS, board.Slug)
	if err != nil {
		return "", fmt.Errorf("add candidate %q/%q: %w", board.ATS, board.Slug, err)
	}
	if company != nil {
		return AlreadyCompany, nil
	}
	return AlreadyCandidate, nil
}

// candidateColumns are the columns of a Candidate, in the order scanCandidate
// reads them.
const candidateColumns = `id, ats, slug, COALESCE(name, ''), COALESCE(website, ''), source, status,
		       passes, jobs_seen, jds_read, examples, COALESCE(vet_error, ''),
		       found_at, COALESCE(vetted_at, ''), COALESCE(next_vet_at, ''),
		       COALESCE(decided_at, ''), COALESCE(asked_at, ''), COALESCE(company_id, 0), COALESCE(added_at, ''),
		       stopped_at_jd_limit`

// scanCandidate reads one row of candidateColumns with scan, the Scan of a
// *sql.Row or a *sql.Rows.
func scanCandidate(scan func(targets ...any) error) (Candidate, error) {
	var c Candidate
	var examplesJSON []byte
	if err := scan(&c.ID, &c.ATS, &c.Slug, &c.Name, &c.Website, &c.Source, &c.Status,
		&c.Passes, &c.JobsSeen, &c.JDsRead, &examplesJSON, &c.VetError,
		&c.FoundAt, &c.VettedAt, &c.NextVetAt,
		&c.DecidedAt, &c.AskedAt, &c.CompanyID, &c.AddedAt,
		&c.IsStoppedAtJDLimit); err != nil {
		return Candidate{}, err
	}
	if err := json.Unmarshal(examplesJSON, &c.Examples); err != nil {
		return Candidate{}, fmt.Errorf("examples of candidate %d: %w", c.ID, err)
	}
	return c, nil
}

// LoadCandidate returns one candidate; an unknown id is ErrUnknownCandidate.
func LoadCandidate(ctx context.Context, db rowQuerier, candidateID int64) (Candidate, error) {
	candidate, err := scanCandidate(db.QueryRowContext(ctx, `
		SELECT `+candidateColumns+`
		FROM candidates
		WHERE id = ?`, candidateID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrUnknownCandidate
	}
	if err != nil {
		return Candidate{}, fmt.Errorf("load candidate %d: %w", candidateID, err)
	}
	return candidate, nil
}

// LoadDueCandidates returns the candidates that are due for a vet at now,
// oldest FoundAt first: the new ones, and the no_match and incomplete ones
// whose next_vet_at has come. A board that got into the company list in the
// meantime, e.g. by hand, is not due.
func LoadDueCandidates(ctx context.Context, db *sql.DB, now time.Time) ([]Candidate, error) {
	due, err := loadCandidates(ctx, db, `
		WHERE (status = ? OR (status IN (?, ?) AND next_vet_at <= ?))
		  AND NOT EXISTS (SELECT 1 FROM companies WHERE ats = candidates.ats AND ats_slug = candidates.slug)
		ORDER BY found_at, id`,
		CandidateNew, CandidateNoMatch, CandidateIncomplete, utcText(now))
	if err != nil {
		return nil, fmt.Errorf("load due candidates: %w", err)
	}
	return due, nil
}

// LoadApprovedCandidates returns the approved boards that are not in the
// company list yet, in the order they are added: most passes first, then
// oldest FoundAt.
func LoadApprovedCandidates(ctx context.Context, db *sql.DB) ([]Candidate, error) {
	approved, err := loadCandidates(ctx, db, `
		WHERE status = ?
		  AND NOT EXISTS (SELECT 1 FROM companies WHERE ats = candidates.ats AND ats_slug = candidates.slug)
		ORDER BY passes DESC, found_at, id`, CandidateApproved)
	if err != nil {
		return nil, fmt.Errorf("load approved candidates: %w", err)
	}
	return approved, nil
}

// LoadCandidatesToAsk returns at most limit boards whose question the owner did
// not get yet, most passes first, then oldest FoundAt. A board that got into
// the company list in the meantime, e.g. by hand, needs no question.
func LoadCandidatesToAsk(ctx context.Context, db *sql.DB, limit int) ([]Candidate, error) {
	toAsk, err := loadCandidates(ctx, db, `
		WHERE status = ? AND asked_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM companies WHERE ats = candidates.ats AND ats_slug = candidates.slug)
		ORDER BY passes DESC, found_at, id
		LIMIT ?`, CandidateAsk, limit)
	if err != nil {
		return nil, fmt.Errorf("load candidates to ask about: %w", err)
	}
	return toAsk, nil
}

// LoadUnsupportedCandidates returns the boards the tool has no client for, by
// name. Of such a row ATS is the job system, Slug the address of the jobs.
func LoadUnsupportedCandidates(ctx context.Context, db *sql.DB) ([]Candidate, error) {
	unsupported, err := loadCandidates(ctx, db, `
		WHERE status = ?
		ORDER BY name COLLATE NOCASE, id`, CandidateUnsupported)
	if err != nil {
		return nil, fmt.Errorf("load unsupported candidates: %w", err)
	}
	return unsupported, nil
}

// LoadCandidatesWithWebsite returns the candidates that were found through a
// website, oldest first.
func LoadCandidatesWithWebsite(ctx context.Context, db *sql.DB) ([]Candidate, error) {
	candidates, err := loadCandidates(ctx, db, `WHERE website IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("load candidates with a website: %w", err)
	}
	return candidates, nil
}

// loadCandidates returns the candidates that whereAndOrder, the end of a
// SELECT, names.
func loadCandidates(ctx context.Context, db *sql.DB, whereAndOrder string, args ...any) ([]Candidate, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+candidateColumns+` FROM candidates `+whereAndOrder, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []Candidate
	for rows.Next() {
		candidate, err := scanCandidate(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// UpdateUnsupportedCandidate gives an unsupported row another ats and slug:
// those of its board, with the status new, or those of another job system, with
// the status unsupported. Nothing changes, and isUpdated is false, when the row
// is not unsupported, or when companies or another candidate has (ats, slug).
// For the status new, an ats not in KnownATS is ErrUnknownATS.
func UpdateUnsupportedCandidate(ctx context.Context, db *sql.DB, candidateID int64, ats, slug string, status CandidateStatus) (isUpdated bool, err error) {
	if status != CandidateUnsupported && !slices.Contains(knownATS, ats) {
		return false, fmt.Errorf("update unsupported candidate %d: %w %q", candidateID, ErrUnknownATS, ats)
	}
	updated, err := changedRows(db.ExecContext(ctx, `
		UPDATE candidates
		SET ats = ?1, slug = ?2, status = ?3
		WHERE id = ?4 AND status = ?5
		  AND NOT EXISTS (SELECT 1 FROM companies WHERE ats = ?1 AND ats_slug = ?2)
		  AND NOT EXISTS (SELECT 1 FROM candidates AS other WHERE other.ats = ?1 AND other.slug = ?2 AND other.id <> ?4)`,
		ats, slug, status, candidateID, CandidateUnsupported))
	if err != nil {
		return false, fmt.Errorf("update unsupported candidate %d: %w", candidateID, err)
	}
	return updated > 0, nil
}

// VetResult is what one vet of a board found.
type VetResult struct {
	IsFinished bool         // false: the numbers are only a part, so they decide nothing
	Passes     int          // jobs that fit the owner
	JobsSeen   int          // jobs in the list its client gives: of a Workday board only the wanted countries and remote
	JDsRead    int          // job descriptions read
	Examples   []VetExample // passing jobs; the first maxVetExamples are saved
	Error      string       // what went wrong, also in a finished vet: "board not found"; "" = nothing

	// IsStoppedAtJDLimit says that jobs were left unread because the vet had sent
	// as many JD requests as it may.
	IsStoppedAtJDLimit bool

	// IsRateLimited says that a 429 ended the vet: the host wants no more
	// requests for now. Not saved.
	IsRateLimited bool
}

// VetRules are the limits that turn a VetResult into a status.
type VetRules struct {
	StrongPasses int           // this many passes: approved without a question
	RevetAfter   time.Duration // a board without a pass is vetted again after this time
	RetryAfter   time.Duration // a vet that did not finish is tried again after this time
}

// decide returns the status after a vet saved at now, and the time of the
// next vet, "" when there is none.
func (rules VetRules) decide(result VetResult, now time.Time) (status CandidateStatus, nextVetAt string) {
	switch {
	case !result.IsFinished:
		return CandidateIncomplete, utcText(now.Add(rules.RetryAfter))
	case result.Passes <= 0:
		return CandidateNoMatch, utcText(now.Add(rules.RevetAfter))
	case result.Passes < rules.StrongPasses:
		return CandidateAsk, ""
	}
	return CandidateApproved, ""
}

// SaveVetResult saves now as the time of the vet, with its result, and returns
// the new status. A row that is skipped, added, unsupported or approved by
// the owner stays as it is: ErrCandidateRefused. An unknown id is
// ErrUnknownCandidate.
func SaveVetResult(ctx context.Context, db *sql.DB, candidateID int64, result VetResult, rules VetRules, now time.Time) (CandidateStatus, error) {
	examples := append([]VetExample{}, result.Examples[:min(len(result.Examples), maxVetExamples)]...) // never nil: JSON "[]", not "null"
	examplesJSON, err := json.Marshal(examples)
	if err != nil {
		return "", fmt.Errorf("save vet result of candidate %d: %w", candidateID, err)
	}
	status, nextVetAt := rules.decide(result, now)
	// "decided_at IS NULL": approved by a vet, not by the owner.
	err = changeCandidate(ctx, db, candidateID, `
		UPDATE candidates
		SET status = ?, passes = ?, jobs_seen = ?, jds_read = ?, examples = ?,
		    vet_error = NULLIF(?, ''), vetted_at = ?, next_vet_at = NULLIF(?, ''),
		    stopped_at_jd_limit = ?
		WHERE id = ?
		  AND (status IN (?, ?, ?, ?) OR (status = ? AND decided_at IS NULL))`,
		status, result.Passes, result.JobsSeen, result.JDsRead, string(examplesJSON),
		result.Error, utcText(now), nextVetAt,
		result.IsStoppedAtJDLimit,
		candidateID,
		CandidateNew, CandidateAsk, CandidateNoMatch, CandidateIncomplete, CandidateApproved)
	if err != nil {
		return "", fmt.Errorf("save vet result of candidate %d: %w", candidateID, err)
	}
	return status, nil
}

// MarkCandidateAsked saves that the owner got the question about the board at
// now. Every status allows it: he may have answered already. An unknown id is
// ErrUnknownCandidate.
func MarkCandidateAsked(ctx context.Context, db *sql.DB, candidateID int64, now time.Time) error {
	err := changeCandidate(ctx, db, candidateID, `UPDATE candidates SET asked_at = ? WHERE id = ?`, utcText(now), candidateID)
	if err != nil {
		return fmt.Errorf("mark candidate %d as asked: %w", candidateID, err)
	}
	return nil
}

// ApproveCandidate saves that the owner wants the board, decided at now. He
// may change his mind until the board is added. A status other than ask,
// approved and skipped is ErrCandidateRefused, an unknown id
// ErrUnknownCandidate.
func ApproveCandidate(ctx context.Context, db *sql.DB, candidateID int64, now time.Time) error {
	return saveDecision(ctx, db, candidateID, CandidateApproved, now)
}

// SkipCandidate saves that the owner does not want the board, decided at
// now, with the rules of ApproveCandidate.
func SkipCandidate(ctx context.Context, db *sql.DB, candidateID int64, now time.Time) error {
	return saveDecision(ctx, db, candidateID, CandidateSkipped, now)
}

// saveDecision sets the status the owner chose.
func saveDecision(ctx context.Context, db *sql.DB, candidateID int64, decision CandidateStatus, now time.Time) error {
	err := changeCandidate(ctx, db, candidateID, `
		UPDATE candidates
		SET status = ?, decided_at = ?
		WHERE id = ? AND status IN (?, ?, ?)`,
		decision, utcText(now),
		candidateID, CandidateAsk, CandidateApproved, CandidateSkipped)
	if err != nil {
		return fmt.Errorf("set candidate %d to %s: %w", candidateID, decision, err)
	}
	return nil
}

// AddApprovedCandidate adds an approved board to the company list at now and
// returns the id of its company, which is called Name, or Slug without one.
// Both rows change or neither: after an error the candidate is as it was. The
// errors are those of AddCompany and MarkCandidateAdded.
// The caller checks the form of the slug first (board.CheckSlug).
func AddApprovedCandidate(ctx context.Context, db *sql.DB, candidate Candidate, now time.Time) (companyID int64, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("add candidate %d to the companies: %w", candidate.ID, err)
	}
	defer tx.Rollback() // undoes everything on an early return; no-op after Commit

	companyID, err = AddCompany(ctx, tx, cmp.Or(candidate.Name, candidate.Slug), candidate.ATS, candidate.Slug)
	if err != nil {
		return 0, err
	}
	if err := MarkCandidateAdded(ctx, tx, candidate.ID, companyID, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("add candidate %d to the companies: %w", candidate.ID, err)
	}
	return companyID, nil
}

// LinkApprovedCompanies marks every approved board that is a company already,
// e.g. added by hand, as added with the id of that company, also one that is
// off. AddedAt stays empty, so they count for no day (CountAddedOnDay).
func LinkApprovedCompanies(ctx context.Context, db *sql.DB, now time.Time) (linked int64, err error) {
	linked, err = changedRows(db.ExecContext(ctx, `
		UPDATE candidates
		SET status = ?, company_id = companies.id, decided_at = COALESCE(decided_at, ?)
		FROM companies
		WHERE candidates.status = ?
		  AND companies.ats = candidates.ats AND companies.ats_slug = candidates.slug`,
		CandidateAdded, utcText(now), CandidateApproved))
	if err != nil {
		return 0, fmt.Errorf("link approved candidates to their companies: %w", err)
	}
	return linked, nil
}

// CountAddedOnDay returns how many boards AddApprovedCandidate added on the
// calendar day (UTC) of now.
func CountAddedOnDay(ctx context.Context, db *sql.DB, now time.Time) (int, error) {
	dayStart := now.UTC().Truncate(24 * time.Hour)
	var added int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM candidates
		WHERE added_at >= ? AND added_at < ?`,
		utcText(dayStart), utcText(dayStart.AddDate(0, 0, 1))).Scan(&added)
	if err != nil {
		return 0, fmt.Errorf("count the boards added on %s: %w", dayStart.Format(time.DateOnly), err)
	}
	return added, nil
}

// MarkCandidateAdded saves that an approved board became company companyID at
// now. decided_at becomes now too, unless the owner decided before. A status
// other than approved is ErrCandidateRefused, an unknown id
// ErrUnknownCandidate.
func MarkCandidateAdded(ctx context.Context, db execer, candidateID, companyID int64, now time.Time) error {
	err := changeCandidate(ctx, db, candidateID, `
		UPDATE candidates
		SET status = ?, company_id = ?, decided_at = COALESCE(decided_at, ?), added_at = ?
		WHERE id = ? AND status = ?`,
		CandidateAdded, companyID, utcText(now), utcText(now),
		candidateID, CandidateApproved)
	if err != nil {
		return fmt.Errorf("mark candidate %d as added: %w", candidateID, err)
	}
	return nil
}

// changeCandidate runs an UPDATE whose WHERE names one candidate and the
// statuses that allow the change: one statement, so no other process can
// change the status in between. No row changed is ErrUnknownCandidate or
// ErrCandidateRefused.
func changeCandidate(ctx context.Context, db execer, candidateID int64, update string, args ...any) error {
	changed, err := changedRows(db.ExecContext(ctx, update, args...))
	if err != nil || changed > 0 {
		return err
	}
	candidate, err := LoadCandidate(ctx, db, candidateID)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: its status is %s", ErrCandidateRefused, candidate.Status)
}

// utcText is a time as the candidates table stores it. All its times have
// this form, so SQL can compare them as text.
func utcText(moment time.Time) string { return moment.UTC().Format(time.RFC3339) }
