package store

// Rules of the candidates (issue #97), checked here:
//
//   - A board is added once: not when it is a company or a candidate already.
//   - Only an unsupported candidate may name an ATS the tool has no client for.
//   - Due for a vet, oldest found first: new; or no_match and incomplete once
//     next_vet_at has come. Never a board that is a company by now.
//   - The result of a vet decides the status and the date of the next vet. It
//     never changes a skipped, an added or an unsupported row, nor one the
//     owner approved.
//   - The owner moves ask to approved or skipped, and between the two until
//     the board is added. Only an approved board can be marked as added.
//   - An unsupported row gets the ats and slug of its board, once there is a
//     client, unless another row or a company has them.
//   - A refused change leaves the row as it is.
//
// All boards here are made up.

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	// foundAt and vettedAt are on a clock one hour ahead: stored is UTC.
	foundAt  = time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("an hour ahead of UTC", 3600))
	vettedAt = time.Date(2026, 12, 20, 11, 0, 0, 0, time.FixedZone("an hour ahead of UTC", 3600))

	foundAtSaved  = "2026-12-01T08:00:00Z"
	vettedAtSaved = "2026-12-20T10:00:00Z"

	// Other numbers than the config will have (#99): a fixed one in the code fails.
	testVetRules = VetRules{StrongPasses: 4, RevetAfter: 10 * 24 * time.Hour, RetryAfter: 6 * time.Hour}
)

var acmeBoard = NewCandidate{ATS: "lever", Slug: "acme", Name: "Acme", Website: "https://acme.example.com", Source: "file:boards.txt"}

func mustAddCandidate(t *testing.T, db *sql.DB, board NewCandidate) {
	t.Helper()
	answer, err := AddCandidate(t.Context(), db, board, foundAt)
	if err != nil || answer != NewlyInserted {
		t.Fatalf("AddCandidate(%+v) = %q, %v; want %q", board, answer, err, NewlyInserted)
	}
}

func mustSaveVetResult(t *testing.T, db *sql.DB, candidateID int64, result VetResult) {
	t.Helper()
	if _, err := SaveVetResult(t.Context(), db, candidateID, result, testVetRules, vettedAt); err != nil {
		t.Fatalf("SaveVetResult(candidate %d, %+v): %v", candidateID, result, err)
	}
}

func mustLoadCandidate(t *testing.T, db *sql.DB, candidateID int64) Candidate {
	t.Helper()
	candidate, err := LoadCandidate(t.Context(), db, candidateID)
	if err != nil {
		t.Fatalf("LoadCandidate(%d): %v", candidateID, err)
	}
	return candidate
}

// ---------------------------------------------------------------------------
// 1. Adding a candidate
// ---------------------------------------------------------------------------

func TestAddCandidate_ThreeAnswers(t *testing.T) {
	db := openTestDB(t)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug, active) VALUES (1, 'Beta', 'ashby', 'beta', 0)`)
	mustAddCandidate(t, db, acmeBoard)
	before := dumpTables(t, db)

	tests := []struct {
		name  string
		board NewCandidate
		want  AddCandidateAnswer
	}{
		{"same ats and slug as a candidate", NewCandidate{ATS: "lever", Slug: "acme", Name: "Other name", Source: "manual"}, AlreadyCandidate},
		{"same ats and slug as a company, also one that is off", NewCandidate{ATS: "ashby", Slug: "beta", Source: "manual"}, AlreadyCompany},
		{"the same for an unsupported one", NewCandidate{ATS: "ashby", Slug: "beta", Source: "manual", IsUnsupported: true}, AlreadyCompany},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer, err := AddCandidate(t.Context(), db, tt.board, vettedAt)
			if err != nil || answer != tt.want {
				t.Errorf("AddCandidate = %q, %v; want %q", answer, err, tt.want)
			}
			if after := dumpTables(t, db); !reflect.DeepEqual(after, before) {
				t.Errorf("the database changed:\n before %v\n after  %v", before, after)
			}
		})
	}

	t.Run("same slug on another ats is another board", func(t *testing.T) {
		mustAddCandidate(t, db, NewCandidate{ATS: "ashby", Slug: "acme", Source: "manual"})
	})
	t.Run("the inserted row", func(t *testing.T) {
		want := Candidate{ID: 1, ATS: "lever", Slug: "acme", Name: "Acme", Website: "https://acme.example.com",
			Source: "file:boards.txt", Status: CandidateNew, Examples: []VetExample{}, FoundAt: foundAtSaved}
		if got := mustLoadCandidate(t, db, 1); !reflect.DeepEqual(got, want) {
			t.Errorf("candidate = %+v\n want      %+v", got, want)
		}
	})
}

// An added board is in both tables: the company counts.
func TestAddCandidate_AnAddedBoardIsACompany(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'lever', 'acme')`)

	answer, err := AddCandidate(t.Context(), db, acmeBoard, vettedAt)
	if err != nil || answer != AlreadyCompany {
		t.Errorf("AddCandidate = %q, %v; want %q", answer, err, AlreadyCompany)
	}
}

func TestAddCandidate_OnlyAnUnsupportedOneNamesAnyATS(t *testing.T) {
	db := openTestDB(t)
	board := NewCandidate{ATS: "example-ats.test", Slug: "https://acme.example.com/careers", Source: "manual"}

	if _, err := AddCandidate(t.Context(), db, board, foundAt); !errors.Is(err, ErrUnknownATS) {
		t.Errorf("unknown ats: err = %v, want ErrUnknownATS", err)
	}
	// The text can come from a public file: no line break gets into a log line.
	_, err := AddCandidate(t.Context(), db, NewCandidate{ATS: "a\nb", Slug: "c\x1b[31m\nd", Source: "manual"}, foundAt)
	if err == nil || strings.ContainsAny(err.Error(), "\n\x1b") {
		t.Errorf("err = %q, want an error without control characters", err)
	}
	if rows := dumpTables(t, db)["candidates"]; len(rows) != 0 {
		t.Errorf("candidates = %v, want no row", rows)
	}

	board.IsUnsupported = true
	for i, ats := range []string{"example-ats.test", "lever"} {
		board.ATS = ats
		mustAddCandidate(t, db, board)
		if got := mustLoadCandidate(t, db, int64(i+1)); got.Status != CandidateUnsupported || got.ATS != ats {
			t.Errorf("candidate = %+v, want ats %q and status unsupported", got, ats)
		}
	}
}

// SQL queries find what is missing with IS NULL; the Go side reads "".
func TestCandidate_EmptyIsStoredAsNULL(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, NewCandidate{ATS: "lever", Slug: "acme", Source: "manual"})
	mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 1})
	if saved := dump(t, db, `SELECT name, website, vet_error, next_vet_at FROM candidates`); saved != "<nil> <nil> <nil> <nil>\n" {
		t.Errorf("name, website, vet_error, next_vet_at = %s want all NULL", saved)
	}
}

// ---------------------------------------------------------------------------
// 2. Due for a vet
// ---------------------------------------------------------------------------

func TestLoadDueCandidates(t *testing.T) {
	const (
		past   = "2026-12-20T09:59:59Z"
		future = "2026-12-20T10:00:01Z"
	)
	db := openTestDB(t)
	// The names say what is expected; the ids are not in the order of found_at.
	mustExec(t, db, `INSERT INTO candidates (id, ats, slug, source, status, found_at, next_vet_at) VALUES
		(1, 'lever', 'fifth: found last',           'manual', 'new',         '2026-12-09T00:00:00Z', NULL),
		(2, 'lever', 'third: date has come',        'manual', 'no_match',    '2026-12-03T00:00:00Z', ?1),
		(3, 'lever', 'first: found first',          'manual', 'incomplete',  '2026-12-01T00:00:00Z', ?1),
		(4, 'lever', 'second: date is now',         'manual', 'incomplete',  '2026-12-02T00:00:00Z', ?2),
		(5, 'lever', 'fourth: same time, later id', 'manual', 'new',         '2026-12-03T00:00:00Z', NULL),
		(6, 'lever', 'not yet (no_match)',          'manual', 'no_match',    '2026-11-01T00:00:00Z', ?3),
		(7, 'lever', 'not yet (incomplete)',        'manual', 'incomplete',  '2026-11-01T00:00:00Z', ?3),
		(8, 'lever', 'never: ask',                  'manual', 'ask',         '2026-11-01T00:00:00Z', ?1),
		(9, 'lever', 'never: approved',             'manual', 'approved',    '2026-11-01T00:00:00Z', ?1),
		(10, 'lever', 'never: skipped',             'manual', 'skipped',     '2026-11-01T00:00:00Z', ?1),
		(11, 'lever', 'never: added',               'manual', 'added',       '2026-11-01T00:00:00Z', ?1),
		(12, 'x.test', 'never: unsupported',        'manual', 'unsupported', '2026-11-01T00:00:00Z', ?1),
		(13, 'lever', 'never: a company by now',    'manual', 'new',         '2026-11-01T00:00:00Z', NULL)`,
		past, vettedAtSaved, future)
	mustExec(t, db, `INSERT INTO companies (name, ats, ats_slug) VALUES ('Acme', 'lever', 'never: a company by now'),
		('Beta', 'ashby', 'first: found first')`) // the same slug on another ats is another board

	due, err := LoadDueCandidates(t.Context(), db, vettedAt)
	if err != nil {
		t.Fatalf("LoadDueCandidates: %v", err)
	}
	var slugs []string
	for _, candidate := range due {
		slugs = append(slugs, candidate.Slug)
	}
	want := []string{"first: found first", "second: date is now", "third: date has come", "fourth: same time, later id", "fifth: found last"}
	if !slices.Equal(slugs, want) {
		t.Errorf("due = %q\n want %q", slugs, want)
	}
}

// ---------------------------------------------------------------------------
// 3. The result of a vet
// ---------------------------------------------------------------------------

func TestSaveVetResult_StatusAndNextDate(t *testing.T) {
	const (
		in6Hours  = "2026-12-20T16:00:00Z" // testVetRules.RetryAfter
		in10Days  = "2026-12-30T10:00:00Z" // testVetRules.RevetAfter
		noNextVet = ""
		askedAt   = "2026-12-18T00:00:00Z"
	)
	examples := []VetExample{{Title: "R&D Engineer", Location: "Oslo"}, {Title: "Site Reliability Engineer"}}
	tests := []struct {
		name          string
		result        VetResult
		wantStatus    CandidateStatus
		wantNextVetAt string
	}{
		// --- finished ---
		{"as many passes as strong_passes", VetResult{IsFinished: true, Passes: 4, JobsSeen: 640, JDsRead: 12, Examples: examples}, CandidateApproved, noNextVet},
		{"one pass less than strong_passes", VetResult{IsFinished: true, Passes: 3, JobsSeen: 85, Examples: examples}, CandidateAsk, noNextVet},
		{"one pass", VetResult{IsFinished: true, Passes: 1, JobsSeen: 85, Examples: examples[:1]}, CandidateAsk, noNextVet},
		{"stopped at the JD limit", VetResult{IsFinished: true, Passes: 2, JobsSeen: 640, JDsRead: 200, IsStoppedAtJDLimit: true}, CandidateAsk, noNextVet},
		{"no pass", VetResult{IsFinished: true, JobsSeen: 85, JDsRead: 80}, CandidateNoMatch, in10Days},
		{"no board is a finished vet with an error text", VetResult{IsFinished: true, Error: "board not found"}, CandidateNoMatch, in10Days},
		// --- not finished ---
		{"stopped before the first pass", VetResult{JobsSeen: 85, JDsRead: 3, Error: "status 429"}, CandidateIncomplete, in6Hours},
		{"stopped after many passes", VetResult{Passes: 9, JobsSeen: 85, JDsRead: 30, Examples: examples, Error: "status 429"}, CandidateIncomplete, in6Hours},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestDB(t)
			mustAddCandidate(t, db, acmeBoard)
			// What an earlier vet left must be gone; asked_at is not from a vet.
			mustExec(t, db, `UPDATE candidates SET status = 'incomplete', passes = 77, jobs_seen = 77, jds_read = 77,
				examples = '[{"title":"old","location":"old"}]', vet_error = 'old', vetted_at = '2026-12-18T00:00:00Z', next_vet_at = '2026-12-19T00:00:00Z', stopped_at_jd_limit = 1, asked_at = ?`, askedAt)

			status, err := SaveVetResult(t.Context(), db, 1, tt.result, testVetRules, vettedAt)
			if err != nil || status != tt.wantStatus {
				t.Errorf("SaveVetResult = %q, %v; want %q", status, err, tt.wantStatus)
			}

			want := Candidate{ID: 1, ATS: "lever", Slug: "acme", Name: "Acme", Website: "https://acme.example.com", Source: "file:boards.txt",
				Status: tt.wantStatus, Passes: tt.result.Passes, JobsSeen: tt.result.JobsSeen, JDsRead: tt.result.JDsRead,
				Examples: append([]VetExample{}, tt.result.Examples...), VetError: tt.result.Error,
				FoundAt: foundAtSaved, VettedAt: vettedAtSaved, NextVetAt: tt.wantNextVetAt, AskedAt: askedAt,
				IsStoppedAtJDLimit: tt.result.IsStoppedAtJDLimit}
			if got := mustLoadCandidate(t, db, 1); !reflect.DeepEqual(got, want) {
				t.Errorf("candidate = %+v\n want      %+v", got, want)
			}
		})
	}
}

func TestSaveVetResult_KeepsTheFirstThreeExamples(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 4,
		Examples: []VetExample{{"a", "Oslo"}, {"b", "Oslo"}, {"c", "Oslo"}, {"d", "Oslo"}}})

	// The stored text: the messages of a later phase and SQL queries read it.
	const want = `[{"title":"a","location":"Oslo"},{"title":"b","location":"Oslo"},{"title":"c","location":"Oslo"}]`
	if saved := dump(t, db, `SELECT examples FROM candidates`); saved != want+"\n" {
		t.Errorf("examples = %s want %s", saved, want)
	}
}

func TestSaveVetResult_NeverChangesAClosedRow(t *testing.T) {
	tests := []struct {
		name  string
		close func(t *testing.T, db *sql.DB) // brings candidate 1, at ask, to its end
	}{
		{"skipped", func(t *testing.T, db *sql.DB) {
			if err := SkipCandidate(t.Context(), db, 1, vettedAt); err != nil {
				t.Fatal(err)
			}
		}},
		{"approved by the owner", func(t *testing.T, db *sql.DB) {
			if err := ApproveCandidate(t.Context(), db, 1, vettedAt); err != nil {
				t.Fatal(err)
			}
		}},
		{"added", func(t *testing.T, db *sql.DB) {
			mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 5})
			mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (7, 'Acme', 'lever', 'acme')`)
			if err := MarkCandidateAdded(t.Context(), db, 1, 7, vettedAt); err != nil {
				t.Fatal(err)
			}
		}},
		{"unsupported", func(t *testing.T, db *sql.DB) {
			mustExec(t, db, `UPDATE candidates SET status = 'unsupported'`)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestDB(t)
			mustAddCandidate(t, db, acmeBoard)
			mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 2})
			tt.close(t, db)
			before := mustLoadCandidate(t, db, 1)

			for _, result := range []VetResult{{IsFinished: true, Passes: 9}, {IsFinished: true}, {Error: "status 429"}} {
				_, err := SaveVetResult(t.Context(), db, 1, result, testVetRules, vettedAt.Add(time.Hour))
				if !errors.Is(err, ErrCandidateRefused) {
					t.Errorf("SaveVetResult(%+v): err = %v, want ErrCandidateRefused", result, err)
				}
			}
			if after := mustLoadCandidate(t, db, 1); !reflect.DeepEqual(after, before) {
				t.Errorf("candidate = %+v\n want      %+v", after, before)
			}
		})
	}
}

// 'approved' without decided_at: nobody but a vet approved the board.
func TestSaveVetResult_ChangesEveryOpenRow(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	for _, status := range []CandidateStatus{CandidateNew, CandidateAsk, CandidateNoMatch, CandidateIncomplete, CandidateApproved} {
		mustExec(t, db, `UPDATE candidates SET status = ?, passes = 77`, status)
		mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 1})
		if got := mustLoadCandidate(t, db, 1); got.Status != CandidateAsk || got.Passes != 1 {
			t.Errorf("a vet with 1 pass at %q: status %q with %d passes, want ask with 1", status, got.Status, got.Passes)
		}
	}
}

// ---------------------------------------------------------------------------
// 4. The owner's decision, and the add
// ---------------------------------------------------------------------------

func TestCandidate_TheOwnerDecidesUntilItIsAdded(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (7, 'Acme', 'lever', 'acme')`)
	mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 2})
	want := mustLoadCandidate(t, db, 1) // each step changes only the fields it names

	approve := func(hour int) error {
		return ApproveCandidate(t.Context(), db, 1, vettedAt.Add(time.Duration(hour)*time.Hour))
	}
	skip := func(hour int) error {
		return SkipCandidate(t.Context(), db, 1, vettedAt.Add(time.Duration(hour)*time.Hour))
	}
	markAdded := func(hour int) error {
		return MarkCandidateAdded(t.Context(), db, 1, 7, vettedAt.Add(time.Duration(hour)*time.Hour))
	}
	steps := []struct {
		name          string
		change        func(hour int) error
		wantErr       error
		wantStatus    CandidateStatus
		wantDecidedAt string
		wantCompanyID int64
		wantAddedAt   string
	}{
		{"ask is not added yet", markAdded, ErrCandidateRefused, CandidateAsk, "", 0, ""},
		{"ask to approved", approve, nil, CandidateApproved, "2026-12-20T11:00:00Z", 0, ""},
		{"approved to skipped", skip, nil, CandidateSkipped, "2026-12-20T12:00:00Z", 0, ""},
		{"skipped is never added", markAdded, ErrCandidateRefused, CandidateSkipped, "2026-12-20T12:00:00Z", 0, ""},
		{"skipped to approved", approve, nil, CandidateApproved, "2026-12-20T14:00:00Z", 0, ""},
		{"approved to added keeps the time of the decision", markAdded, nil, CandidateAdded, "2026-12-20T14:00:00Z", 7, "2026-12-20T15:00:00Z"},
		{"added is not skipped", skip, ErrCandidateRefused, CandidateAdded, "2026-12-20T14:00:00Z", 7, "2026-12-20T15:00:00Z"},
		{"added is not approved", approve, ErrCandidateRefused, CandidateAdded, "2026-12-20T14:00:00Z", 7, "2026-12-20T15:00:00Z"},
		{"added is not added again", markAdded, ErrCandidateRefused, CandidateAdded, "2026-12-20T14:00:00Z", 7, "2026-12-20T15:00:00Z"},
	}
	for hour, step := range steps {
		if err := step.change(hour); !errors.Is(err, step.wantErr) {
			t.Errorf("%s: err = %v, want %v", step.name, err, step.wantErr)
		}
		want.Status, want.DecidedAt, want.CompanyID, want.AddedAt = step.wantStatus, step.wantDecidedAt, step.wantCompanyID, step.wantAddedAt
		if got := mustLoadCandidate(t, db, 1); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: candidate = %+v\n want %+v", step.name, got, want)
		}
	}
}

func TestMarkCandidateAdded_ApprovedByAVetGetsTheTimeOfTheAdd(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (7, 'Acme', 'lever', 'acme')`)
	mustSaveVetResult(t, db, 1, VetResult{IsFinished: true, Passes: 5})

	if err := MarkCandidateAdded(t.Context(), db, 1, 99, vettedAt); err == nil {
		t.Error("marked as added with company 99, which does not exist")
	}
	if err := MarkCandidateAdded(t.Context(), db, 1, 7, vettedAt); err != nil {
		t.Fatalf("MarkCandidateAdded: %v", err)
	}
	if got := mustLoadCandidate(t, db, 1); got.Status != CandidateAdded || got.DecidedAt != vettedAtSaved || got.CompanyID != 7 {
		t.Errorf("candidate = %+v, want added at %s as company 7", got, vettedAtSaved)
	}
}

// Both candidates take the same steps, the second one always a step behind.
// Step 2 also shows that the owner may skip what only a vet approved.
func TestCandidate_AChangeTouchesOnlyItsOwnRow(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	mustAddCandidate(t, db, NewCandidate{ATS: "lever", Slug: "beta", Source: "manual"})
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Acme', 'lever', 'acme'), (2, 'Beta', 'lever', 'beta')`)

	steps := []struct {
		name   string
		change func(candidateID int64) error
	}{
		{"SaveVetResult", func(candidateID int64) error {
			_, err := SaveVetResult(t.Context(), db, candidateID, VetResult{IsFinished: true, Passes: 4}, testVetRules, vettedAt)
			return err
		}},
		{"MarkCandidateAsked", func(candidateID int64) error { return MarkCandidateAsked(t.Context(), db, candidateID, vettedAt) }},
		{"SkipCandidate", func(candidateID int64) error { return SkipCandidate(t.Context(), db, candidateID, vettedAt) }},
		{"ApproveCandidate", func(candidateID int64) error { return ApproveCandidate(t.Context(), db, candidateID, vettedAt) }},
		{"MarkCandidateAdded", func(candidateID int64) error {
			return MarkCandidateAdded(t.Context(), db, candidateID, candidateID, vettedAt)
		}},
	}
	for _, step := range steps {
		before := mustLoadCandidate(t, db, 2)
		if err := step.change(1); err != nil {
			t.Fatalf("%s(1): %v", step.name, err)
		}
		if after := mustLoadCandidate(t, db, 2); after.ID != 2 || !reflect.DeepEqual(after, before) {
			t.Errorf("%s(1) changed candidate 2:\n before %+v\n after  %+v", step.name, before, after)
		}
		if err := step.change(2); err != nil {
			t.Fatalf("%s(2): %v", step.name, err)
		}
	}
}

// The owner decides only what was asked; the rest waits for its vet.
func TestCandidate_NoDecisionBeforeTheVet(t *testing.T) {
	db := openTestDB(t)
	mustAddCandidate(t, db, acmeBoard)
	for _, status := range []CandidateStatus{CandidateNew, CandidateNoMatch, CandidateIncomplete, CandidateUnsupported} {
		mustExec(t, db, `UPDATE candidates SET status = ?`, status)
		for name, decide := range map[string]func() error{
			"ApproveCandidate": func() error { return ApproveCandidate(t.Context(), db, 1, vettedAt) },
			"SkipCandidate":    func() error { return SkipCandidate(t.Context(), db, 1, vettedAt) },
		} {
			if err := decide(); !errors.Is(err, ErrCandidateRefused) {
				t.Errorf("%s at %q: err = %v, want ErrCandidateRefused", name, status, err)
			}
			if got := mustLoadCandidate(t, db, 1); got.Status != status || got.DecidedAt != "" {
				t.Errorf("%s at %q: the row is %+v, want it unchanged", name, status, got)
			}
		}
	}
}

func TestCandidate_UnknownIDIsAnError(t *testing.T) {
	db := openTestDB(t)
	_, vetErr := SaveVetResult(t.Context(), db, 99, VetResult{IsFinished: true}, testVetRules, vettedAt)
	for name, err := range map[string]error{
		"SaveVetResult":      vetErr,
		"MarkCandidateAsked": MarkCandidateAsked(t.Context(), db, 99, vettedAt),
		"ApproveCandidate":   ApproveCandidate(t.Context(), db, 99, vettedAt),
		"SkipCandidate":      SkipCandidate(t.Context(), db, 99, vettedAt),
		"MarkCandidateAdded": MarkCandidateAdded(t.Context(), db, 99, 1, vettedAt),
	} {
		if !errors.Is(err, ErrUnknownCandidate) {
			t.Errorf("%s: err = %v, want ErrUnknownCandidate", name, err)
		}
	}
}

func TestUpdateUnsupportedCandidate(t *testing.T) {
	for _, tt := range []struct {
		name        string
		candidateID int64
		ats, slug   string
		status      CandidateStatus
		wantUpdated bool
	}{
		{"its board has a client now", 1, "lever", "free", CandidateNew, true},
		{"another job system", 1, "other-ats.test", "https://jobs.other-ats.test/acme", CandidateUnsupported, true},
		{"the board is another candidate", 1, "lever", "taken", CandidateNew, false},
		{"the board is a company", 1, "ashby", "beta", CandidateNew, false},
		{"a row that is not unsupported", 2, "lever", "free", CandidateNew, false},
		{"no such row", 9, "lever", "free", CandidateNew, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestDB(t)
			mustAddCandidate(t, db, NewCandidate{ATS: "example-ats.test", Slug: "https://jobs.example-ats.test/acme", Name: "Acme", Website: "https://acme.example.com", Source: "manual", IsUnsupported: true})
			mustAddCandidate(t, db, NewCandidate{ATS: "lever", Slug: "taken", Source: "manual"})
			mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (1, 'Beta', 'ashby', 'beta')`)
			want, before := mustLoadCandidate(t, db, 1), dumpTables(t, db)

			isUpdated, err := UpdateUnsupportedCandidate(t.Context(), db, tt.candidateID, tt.ats, tt.slug, tt.status)

			if err != nil || isUpdated != tt.wantUpdated {
				t.Fatalf("updated = %t, %v; want %t", isUpdated, err, tt.wantUpdated)
			}
			if !tt.wantUpdated {
				if after := dumpTables(t, db); !reflect.DeepEqual(after, before) {
					t.Errorf("the database changed:\n before %v\n after  %v", before, after)
				}
				return
			}
			want.ATS, want.Slug, want.Status = tt.ats, tt.slug, tt.status // the name, the website and found_at stay
			if got := mustLoadCandidate(t, db, 1); !reflect.DeepEqual(got, want) {
				t.Errorf("candidate = %+v\n want      %+v", got, want)
			}
		})
	}

	if _, err := UpdateUnsupportedCandidate(t.Context(), openTestDB(t), 1, "example-ats.test", "acme", CandidateNew); !errors.Is(err, ErrUnknownATS) {
		t.Errorf("new with an unknown ats: err = %v, want ErrUnknownATS", err)
	}
}

// ---------------------------------------------------------------------------
// 5. The migration
// ---------------------------------------------------------------------------

// 015 on a database with data (like the VM): every old row stays as it is,
// and the new table takes a candidate.
func TestMigrate015_KeepsEveryRow(t *testing.T) {
	db := openDBBefore(t, "migrations/015")
	addScoredJob(t, db)
	mustSetProgress(t, db, 1, ProgressApplied, "by mail")
	mustSaveFeedback(t, db, Feedback{JobID: 1, Verdict: VerdictLike})
	before := dumpTables(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (015): %v", err)
	}

	after := dumpTables(t, db)
	delete(before, "schema_migrations") // gets one more row
	for table, rows := range before {
		if !reflect.DeepEqual(after[table], rows) {
			t.Errorf("%s = %v, want %v", table, after[table], rows)
		}
	}
	mustAddCandidate(t, db, acmeBoard)
	// A misspelt status would never be due, never asked and never added.
	if _, err := db.Exec(`UPDATE candidates SET status = 'nomatch'`); err == nil {
		t.Error("status = 'nomatch' was stored, want the CHECK to refuse it")
	}
}

// 016 on a database with candidates: every row stays as it is, and no board
// counts as added on any day.
func TestMigrate016_KeepsEveryCandidate(t *testing.T) {
	db := openDBBefore(t, "migrations/016")
	mustExec(t, db, `INSERT INTO companies (id, name, ats, ats_slug) VALUES (7, 'Acme', 'lever', 'acme')`)
	mustExec(t, db, `INSERT INTO candidates (id, ats, slug, source, status, passes, found_at, decided_at, company_id) VALUES
		(1, 'lever', 'acme', 'manual', 'added', 5, '2026-12-01T08:00:00Z', ?, 7),
		(2, 'lever', 'beta', 'manual', 'new', 0, '2026-12-01T08:00:00Z', NULL, NULL)`, vettedAtSaved)
	const oldColumns = `SELECT id, ats, slug, source, status, passes, found_at, decided_at, company_id FROM candidates ORDER BY id`
	before := dump(t, db, oldColumns)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (016): %v", err)
	}

	if after := dump(t, db, oldColumns); after != before {
		t.Errorf("candidates = %s want %s", after, before)
	}
	if added, err := CountAddedOnDay(t.Context(), db, vettedAt); err != nil || added != 0 {
		t.Errorf("CountAddedOnDay = %d, %v; want 0", added, err)
	}
}

// 017 on a database with candidates: every row stays as it is, and none says
// that its vet stopped at the limit.
func TestMigrate017_KeepsEveryCandidate(t *testing.T) {
	db := openDBBefore(t, "migrations/017")
	mustExec(t, db, `INSERT INTO candidates (id, ats, slug, source, status, passes, jds_read, found_at, asked_at) VALUES
		(1, 'workday', 'acme/wd1/jobs', 'manual', 'ask', 2, 200, '2026-12-01T08:00:00Z', ?),
		(2, 'lever', 'beta', 'manual', 'new', 0, 0, '2026-12-01T08:00:00Z', NULL)`, vettedAtSaved)
	const oldColumns = `SELECT id, ats, slug, source, status, passes, jds_read, found_at, asked_at FROM candidates ORDER BY id`
	before := dump(t, db, oldColumns)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate (017): %v", err)
	}

	if after := dump(t, db, oldColumns); after != before {
		t.Errorf("candidates = %s want %s", after, before)
	}
	if candidate := mustLoadCandidate(t, db, 1); candidate.IsStoppedAtJDLimit {
		t.Error("the old row says that its vet stopped at the JD limit, want no")
	}
}
