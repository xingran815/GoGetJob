package main

import (
	"os"
	"path/filepath"
	"slices"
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
type_drop: [Intern]
title_deny:
  - recruiter
  - head of
location_keep: [remote]
location_remote_only: [freedonia]
location_deny: [united states]
location_codes: [tx]
`))
		if err != nil || !ok {
			t.Fatalf("ok = %v, err = %v, want true, nil", ok, err)
		}
		if !slices.Equal(cfg.TitleDeny, []string{"recruiter", "head of"}) {
			t.Errorf("TitleDeny = %q", cfg.TitleDeny)
		}
		for name, got := range map[string][]string{
			"TypeDrop": cfg.TypeDrop, "LocationKeep": cfg.LocationKeep,
			"LocationRemoteOnly": cfg.LocationRemoteOnly,
			"LocationDeny":       cfg.LocationDeny, "LocationCodes": cfg.LocationCodes,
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

	t.Run("only comments means empty lists", func(t *testing.T) {
		cfg, ok, err := loadPrefilter(write(t, "# nothing yet\n"))
		if !ok || err != nil || len(cfg.TitleDeny) != 0 {
			t.Errorf("cfg = %+v, ok = %v, err = %v", cfg, ok, err)
		}
	})

	t.Run("unknown key is an error", func(t *testing.T) {
		if _, _, err := loadPrefilter(write(t, "title_denny: [x]\n")); err == nil {
			t.Error("err = nil, want an error for the typo title_denny")
		}
	})
}
