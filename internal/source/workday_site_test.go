package source

import (
	"context"
	"reflect"
	"slices"
	"testing"
)

// Boards without a country facet: the site facet ("locations") is the
// place filter instead (issue #22 part A).

// wdSites are made-up site names in the shapes real boards use.
var wdSites = []string{"Peru, Sample Town", "Demo Springs, Kenya", "JPN-Osaka", "Example City"}

// wdLocationType is a remote facet: a value "Remote" in "Location Type".
var wdLocationType = wdFacet("locationType", "Office", "Remote")

// Recorded real page: no country facet, a site facet "locations" inside the
// group "locationMainGroup", total 2902 (above the cap), no remote value.
func TestWorkdaySite_FindsSiteFacetInRecordedPage(t *testing.T) {
	const path = "testdata/workday_recorded_site_facet.json"
	// The recorded facet says "Shenzhen, China" 1 and "Xian, China" 6,
	// so 6 filtered jobs fit.
	client, log := newTestWorkday(t, wdFixtureBoard(t, path, 6), "china")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !slices.Equal(wdJobIDs(jobs), wdIDs("JR", 6)) {
		t.Errorf("job ids = %v, want the 6 jobs of the filtered answer", wdJobIDs(jobs))
	}

	want := map[string][]string{
		"locations": facetCountryIDs(t, path, "locationMainGroup", "locations",
			[]string{"Shenzhen, China", "Xian, China"}),
	}
	if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
		t.Errorf("second request appliedFacets = %v, want %v", got, want)
	}
	if n := log.count(); n != 2 {
		t.Errorf("%d requests, want 2: the board has no remote value", n)
	}
}

// A top-level site facet, with a remote value elsewhere: query 1 asks for
// the wanted sites, query 2 for the remote jobs.
func TestWorkdaySite_WantedSitesPlusRemoteJobs(t *testing.T) {
	facets := wdFacets(wdFacet("locations", wdSites...), wdLocationType)
	board := wdBoard(func(applied map[string][]string) []string {
		switch {
		case len(applied) == 0:
			return wdIDs("ALL", 15) // the sites count 20: they cover the board
		case applied["locationType"] != nil:
			return wdIDs("RM", wdJobsPerCountry)
		}
		return wdIDs("JR", wdJobsPerCountry)
	}, facets)

	client, log := newTestWorkday(t, board, "peru", "remote")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	wantIDs := append(wdIDs("JR", wdJobsPerCountry), wdIDs("RM", wdJobsPerCountry)...)
	if !slices.Equal(wdJobIDs(jobs), wantIDs) {
		t.Errorf("job ids = %v, want %v: the wanted site's jobs, then the remote ones", wdJobIDs(jobs), wantIDs)
	}

	wantFilters := []map[string][]string{
		{"locations": {wdID("Peru, Sample Town")}},
		{"locationType": {wdID("Remote")}},
	}
	for i, want := range wantFilters {
		if got := log.listBody(t, i+1).AppliedFacets; !reflect.DeepEqual(got, want) {
			t.Errorf("request %d appliedFacets = %v, want %v", i+1, got, want)
		}
	}
	if n := log.count(); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
}

// Site names follow the same whole-word rule as country names.
func TestWorkdaySite_SiteNameMustMatchWholeWords(t *testing.T) {
	tests := []struct {
		keep string
		want []string // descriptors of the applied sites
	}{
		{"peru", []string{"Peru, Sample Town"}},
		{"sample town", []string{"Peru, Sample Town"}},
		{"kenya", []string{"Demo Springs, Kenya"}},
		{"osaka", []string{"JPN-Osaka"}},
		{"jpn", []string{"JPN-Osaka"}},
		{"per", nil}, // part of a word: no match
	}
	for _, test := range tests {
		t.Run(test.keep, func(t *testing.T) {
			facets := wdFacets(wdFacet("locations", wdSites...))
			client, log := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), test.keep)
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if test.want == nil {
				if len(jobs) != 0 || log.count() != 1 {
					t.Errorf("Fetch = %v in %d requests, want no job after 1 request", wdJobIDs(jobs), log.count())
				}
				return
			}
			var wantIDs []string
			for _, site := range test.want {
				wantIDs = append(wantIDs, wdID(site))
			}
			want := map[string][]string{"locations": wantIDs}
			if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
				t.Errorf("second request appliedFacets = %v, want %v", got, want)
			}
		})
	}
}

// Boards name the site facet "locations" or "Location", at the top or
// inside a group.
func TestWorkdaySite_SiteFacetNames(t *testing.T) {
	tests := map[string]string{
		"locations, top level": wdFacets(wdFacet("locations", wdSites...)),
		"Location, top level":  wdFacets(wdFacet("Location", wdSites...)),
		"locations, in a group": `[{"facetParameter":"locationMainGroup","values":[` +
			wdFacet("locations", wdSites...) + `]}]`,
	}
	for name, facets := range tests {
		t.Run(name, func(t *testing.T) {
			client, _ := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "peru")
			jobs, err := client.Fetch(context.Background(), wdSlug)
			if err != nil || !slices.Equal(wdJobIDs(jobs), wdIDs("JR", wdJobsPerCountry)) {
				t.Errorf("Fetch = %v, %v; want the %d filtered jobs", wdJobIDs(jobs), err, wdJobsPerCountry)
			}
		})
	}
}

// A board with both facets is filtered by country, not by site.
func TestWorkdaySite_CountryFacetWinsOverSiteFacet(t *testing.T) {
	facets := wdFacets(wdFacet("locations", wdSites...), wdFacet("Country", wdWorld...))
	client, log := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "japan", "osaka")
	if _, err := client.Fetch(context.Background(), wdSlug); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	want := map[string][]string{"Country": {wdID("Japan")}}
	if got := log.listBody(t, 1).AppliedFacets; !reflect.DeepEqual(got, want) {
		t.Errorf("second request appliedFacets = %v, want %v", got, want)
	}
}

// The site facet must cover the board like the country facet: every job
// has a site. One that does not is not used; the small board is read whole.
func TestWorkdaySite_SiteFacetMustCoverTheWholeBoard(t *testing.T) {
	ids := wdIDs("ALL", 30)
	facets := wdFacets(wdFacetWithCount("locations", 2, wdSites...)) // 8 of 30 jobs
	client, log := newTestWorkday(t, wdWholeBoard(ids, facets), "peru")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || !slices.Equal(wdJobIDs(jobs), ids) {
		t.Errorf("Fetch = %v, %v; want all 30 jobs of the board", wdJobIDs(jobs), err)
	}
	if got := log.appliedFacetsText(t, 1); got != "{}" {
		t.Errorf("second request appliedFacets = %s, want {}", got)
	}
}

func TestWorkdaySite_NoWantedSiteGivesEmptyBoard(t *testing.T) {
	facets := wdFacets(wdFacet("locations", wdSites...))
	client, log := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "japan")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err != nil || jobs == nil || len(jobs) != 0 {
		t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", jobs, err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestWorkdaySite_WantedSiteWithoutIDIsAnError(t *testing.T) {
	facets := `[{"facetParameter":"locations","values":[` +
		`{"descriptor":"Peru, Sample Town","count":5},{"descriptor":"Example City","id":"id-example-city","count":5}]}]`
	client, log := newTestWorkday(t, wdFilteredBoard(wdJobsPerCountry, facets), "peru")
	jobs, err := client.Fetch(context.Background(), wdSlug)
	if err == nil || jobs != nil {
		t.Errorf("Fetch = %v, %v; want nil and an error", wdJobIDs(jobs), err)
	}
	if n := log.count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}
