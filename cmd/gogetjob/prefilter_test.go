package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadPrefilter(t *testing.T) {
	write := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "prefilter.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("reads the lists", func(t *testing.T) {
		cfg, ok, err := loadPrefilter(write(t, `
employment_type_drop: [Intern]
department_drop: [finance]
title_drop:
  - recruiter
  - head of
boost: [zorb, flux capacitor]
location:
  keep: [remote]
  drop: [united states]
  drop_unless_remote: [freedonia]
  us_codes_drop: [tx]
`))
		if err != nil || !ok {
			t.Fatalf("ok = %v, err = %v, want true, nil", ok, err)
		}
		if !slices.Equal(cfg.TitleDrop, []string{"recruiter", "head of"}) {
			t.Errorf("TitleDrop = %q", cfg.TitleDrop)
		}
		if !slices.Equal(cfg.Boost, []string{"zorb", "flux capacitor"}) {
			t.Errorf("Boost = %q", cfg.Boost)
		}
		for name, got := range map[string][]string{
			"EmploymentTypeDrop": cfg.EmploymentTypeDrop, "DepartmentDrop": cfg.DepartmentDrop,
			"Location.Keep": cfg.Location.Keep,
			"Location.Drop": cfg.Location.Drop, "Location.DropUnlessRemote": cfg.Location.DropUnlessRemote,
			"Location.USCodesDrop": cfg.Location.USCodesDrop,
		} {
			if len(got) != 1 {
				t.Errorf("%s = %q, want one word", name, got)
			}
		}
	})

	t.Run("missing file is not an error", func(t *testing.T) {
		_, ok, err := loadPrefilter(filepath.Join(t.TempDir(), "none.yaml"))
		if ok || err != nil {
			t.Errorf("ok = %v, err = %v, want false, nil", ok, err)
		}
	})

	// An empty file must stop the run: with empty lists every job is kept.
	for name, content := range map[string]string{
		"empty file":     "",
		"only comments":  "# nothing yet\n",
		"keys, no words": "title_drop: []\nlocation:\n  keep: []\n",
		"boost only":     "boost: [zorb]\n", // boost words drop nothing
	} {
		t.Run(name+" is an error", func(t *testing.T) {
			_, ok, err := loadPrefilter(write(t, content))
			if ok || err == nil {
				t.Fatalf("ok = %v, err = %v, want false and an error", ok, err)
			}
			if !strings.Contains(err.Error(), "every word list is empty") {
				t.Errorf("err = %q, want it to say that every word list is empty", err)
			}
		})
	}

	t.Run("unknown key is an error", func(t *testing.T) {
		if _, _, err := loadPrefilter(write(t, "title_dropp: [x]\n")); err == nil {
			t.Error("err = nil, want an error for the typo title_dropp")
		}
	})
}
