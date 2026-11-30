package main

import (
	"context"
	"strings"
	"testing"

	"gogetjob/internal/store"
)

// Rules for `gogetjob company add`:
//   - an ATS whose slug has a fixed form (Workday: tenant/wdN/site) checks
//     it before anything is stored; a wrong slug is refused with a message
//     that names the form, and no company row is written;
//   - a well-formed slug is stored (no request is sent to the board);
//   - an ATS with no slug rule takes any slug, as before.

func TestRunCompany_AddChecksTheSlugWithTheSource(t *testing.T) {
	tests := []struct {
		name       string
		ats, slug  string
		wantStored bool
	}{
		// --- Workday: three parts ---
		{"workday slug with three parts is stored", "workday", "acme/wd1/AcmeCareers", true},
		{"workday slug with two parts is refused", "workday", "acme/AcmeCareers", false},
		{"workday slug with one part is refused", "workday", "acme", false},
		{"workday slug with four parts is refused", "workday", "acme/wd1/AcmeCareers/jobs", false},
		{"workday slug with an empty part is refused", "workday", "acme//AcmeCareers", false},
		{"workday slug with a dot in a part is refused", "workday", "acme.example/wd1/AcmeCareers", false},
		{"workday slug with site and data center swapped is refused", "workday", "acme/AcmeCareers/wd1", false},
		{"workday slug whose middle part is not wdN is refused", "workday", "acme/foo/AcmeCareers", false},
		// --- ATS with no slug rule ---
		{"greenhouse takes any slug", "greenhouse", "acme/with/slashes", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()

			err := runCompany(ctx, db, initSources(nil, 0, nil), []string{"add", tt.ats, tt.slug, "Acme"})

			companies, listErr := store.ListCompanies(ctx, db)
			if listErr != nil {
				t.Fatal(listErr)
			}
			if tt.wantStored {
				if err != nil || len(companies) != 1 {
					t.Fatalf("err = %v, %d companies stored, want nil and 1", err, len(companies))
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want the slug refused")
			}
			if !strings.Contains(err.Error(), "tenant/wdN/site") {
				t.Errorf("err = %q, want it to name the form tenant/wdN/site", err)
			}
			if len(companies) != 0 {
				t.Errorf("%d companies stored after a refused slug, want 0", len(companies))
			}
		})
	}
}
