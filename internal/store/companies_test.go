package store

import (
	"context"
	"errors"
	"testing"
)

func TestAddCompany_ThenList(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	id1, err := AddCompany(ctx, db, "Nebius", "greenhouse", "nebius")
	if err != nil {
		t.Fatalf("AddCompany: %v", err)
	}
	id2, err := AddCompany(ctx, db, "Mistral AI", "lever", "mistral")
	if err != nil {
		t.Fatalf("AddCompany: %v", err)
	}
	if id1 == id2 {
		t.Fatalf("both companies got id %d", id1)
	}

	got, err := ListCompanies(ctx, db)
	if err != nil {
		t.Fatalf("ListCompanies: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d companies, want 2", len(got))
	}
	c := got[0]
	if c.ID != id1 || c.Name != "Nebius" || c.ATS != "greenhouse" || c.Slug != "nebius" {
		t.Errorf("first company = %+v", c)
	}
	if !c.Active {
		t.Errorf("new company should be active")
	}
	if c.LastPolledAt.Valid || c.LastSuccessAt.Valid || c.ConsecutiveFailures != 0 {
		t.Errorf("new company should have no poll history, got %+v", c)
	}
}

func TestAddCompany_Duplicate(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := AddCompany(ctx, db, "Nebius", "greenhouse", "nebius"); err != nil {
		t.Fatalf("AddCompany: %v", err)
	}
	_, err := AddCompany(ctx, db, "Nebius again", "greenhouse", "nebius")
	if !errors.Is(err, ErrCompanyExists) {
		t.Fatalf("duplicate AddCompany err = %v, want ErrCompanyExists", err)
	}

	// Same slug on another ATS is a different company.
	if _, err := AddCompany(ctx, db, "Nebius", "ashby", "nebius"); err != nil {
		t.Fatalf("same slug, other ATS: %v", err)
	}
}

func TestAddCompany_UnknownATS(t *testing.T) {
	db := openTestDB(t)
	// "custom" is allowed by the schema but has no source yet; "lever2" is
	// not allowed at all.
	for _, ats := range []string{"custom", "lever2"} {
		_, err := AddCompany(context.Background(), db, "X", ats, "x")
		if !errors.Is(err, ErrUnknownATS) {
			t.Errorf("AddCompany with ats %q err = %v, want ErrUnknownATS", ats, err)
		}
	}
}

// personio is a known ATS now; custom has a schema value (005) but no source
// yet, so AddCompany still refuses it (see TestAddCompany_UnknownATS).
func TestAddCompany_Personio(t *testing.T) {
	db := openTestDB(t)
	if _, err := AddCompany(context.Background(), db, "Acme", "personio", "acme"); err != nil {
		t.Fatalf("AddCompany personio: %v", err)
	}
}

// smartrecruiters is a known ATS too (migration 005 already allows it).
func TestAddCompany_SmartRecruiters(t *testing.T) {
	db := openTestDB(t)
	if _, err := AddCompany(context.Background(), db, "Acme", "smartrecruiters", "acme"); err != nil {
		t.Fatalf("AddCompany smartrecruiters: %v", err)
	}
}

func TestListCompanies_Empty(t *testing.T) {
	db := openTestDB(t)
	got, err := ListCompanies(context.Background(), db)
	if err != nil {
		t.Fatalf("ListCompanies: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d companies, want 0", len(got))
	}
}

// workday is a known ATS too (migration 005 already allows it). Its slug
// is three values in one word: tenant/wdN/site.
func TestAddCompany_Workday(t *testing.T) {
	db := openTestDB(t)
	if _, err := AddCompany(context.Background(), db, "Acme", "workday", "acme/wd1/AcmeCareers"); err != nil {
		t.Fatalf("AddCompany workday: %v", err)
	}
}

// jsonld is known too (migration 005 already allows it). Its slug is the
// list URL of a career site, with an optional "#filter".
func TestAddCompany_JSONLD(t *testing.T) {
	db := openTestDB(t)
	if _, err := AddCompany(context.Background(), db, "Example Compute", "jsonld", "https://jobs.example.com/sitemap.xml#/job/"); err != nil {
		t.Fatalf("AddCompany jsonld: %v", err)
	}
}
