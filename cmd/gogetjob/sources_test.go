package main

import (
	"slices"
	"sort"
	"testing"
)

// Every ATS that `company add` accepts needs a client in initSources, under
// the same name: a company whose ATS has no client fails every poll.
func TestInitSources_OneClientPerATS(t *testing.T) {
	sources := initSources(0, nil)

	var names []string
	for name, client := range sources {
		names = append(names, name)
		if client.Name() != name {
			t.Errorf("sources[%q].Name() = %q, want the same name", name, client.Name())
		}
	}
	sort.Strings(names)

	want := []string{"ashby", "greenhouse", "lever", "personio", "smartrecruiters", "workday"}
	if !slices.Equal(names, want) {
		t.Errorf("initSources has %v, want %v", names, want)
	}
}
