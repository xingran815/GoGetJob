package source

// Rules checked here (the remote query and the split at the cap of the
// Workday client):
//
//	remote query      a second query {remote facet: [remote id]} finds remote jobs
//	                  outside the wanted countries; query 1 jobs first, then new remote jobs
//	same job twice    found by two queries (or two halves) = one job, not an error
//	requests          one more first page than without a remote value; no first page twice
//	remote value      name "Remote" after trimming and ignoring case; nothing else counts
//	no remote value   behaves as before: no extra request, no error
//	doubt             two facets or two values named Remote, or one without an id = error
//	no wanted country only the remote query runs
//	cap (2000)        countries query: split ids in halves (first half gets the extra one),
//	                  split again while a half is at the cap; one country at the cap = error
//	cap, remote       halves = {remote id} + all countries of the remote-filtered first page
//	                  (also count 0); facet missing, a country without id, or counts
//	                  below the remote total = error
//	sanity            largest applied count <= filtered total <= sum of applied counts
//	                  (halves of the remote query: counts of the remote-filtered page)
//	never partial     any failure in any sub-query = nil jobs and an error
//	nothing found     both queries empty = empty non-nil slice, no error

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	wdCountryParam = "country"      // facetParameter of the fake country facet
	wdRemoteParam  = "locations"    // facetParameter of the fake facet that holds "Remote"
	wdRemoteID     = "id-remote"    // facet id of the value "Remote"
	wdCityCount    = 7              // jobs the fake facet claims for the value "Example City"
	wdCapTotal     = 2000           // a first page never reports more than this
	wdNoFilterText = "none"         // wdFilterText of an empty appliedFacets
	wdGhostPrefix  = "GH"           // ids of jobs a lying fake server adds
	wdSharedPrefix = "SH"           // ids of the job that lives in two countries
	wdCityValue    = "Example City" // made up
)

// --- fake board with filters ---

// wdRecord is one job of a fake board.
type wdRecord struct {
	id        string
	countries []string // country descriptors; none = a job without country
	remote    bool
}

// wdRecords makes n jobs prefix1001... in the given countries.
func wdRecords(prefix string, n int, remote bool, countries ...string) []wdRecord {
	records := make([]wdRecord, n)
	for i, id := range wdIDs(prefix, n) {
		records[i] = wdRecord{id: id, countries: countries, remote: remote}
	}
	return records
}

// wdRemoteBoard is a fake Workday board: it decides every answer from
// appliedFacets and offset, like the real one. The facet counts are the
// real counts of the records, so a board is consistent unless a test lies
// on purpose with one of the hooks.
type wdRemoteBoard struct {
	records   []wdRecord
	countries []string // values of the country facet, in facet order

	// remoteFacet returns the JSON of the facet(s) that hold the remote value,
	// given the number of remote jobs. nil = the default facet; "" = none.
	remoteFacet func(remoteJobs int) string

	// custom answers instead of the board when it returns handled = true.
	custom func(offset int, applied map[string][]string) (answer string, handled bool)

	// tamper changes the job ids a query would return (a lying total).
	tamper func(applied map[string][]string, ids []string) []string

	// mutateFacets changes the facets of a first page.
	mutateFacets func(applied map[string][]string, facets string) string
}

// wdFetched is the result of one Fetch with the requests behind it.
type wdFetched struct {
	jobs []Job
	err  error
	log  *wdLog
}

func (board wdRemoteBoard) fetch(t *testing.T, locationKeep ...string) wdFetched {
	t.Helper()
	client, log := newTestWorkday(t, board.handler(), locationKeep...)
	jobs, err := client.Fetch(context.Background(), wdSlug)
	return wdFetched{jobs: jobs, err: err, log: log}
}

func (board wdRemoteBoard) handler() http.HandlerFunc {
	return wdListHandler(func(offset int, applied map[string][]string) string {
		if board.custom != nil {
			if answer, handled := board.custom(offset, applied); handled {
				return answer
			}
		}
		ids := board.matchingIDs(applied)
		if board.tamper != nil {
			ids = board.tamper(applied, ids)
		}
		if offset >= len(ids) {
			offset = 0 // like the real API
		}
		end := min(offset+wdPageSize, len(ids))
		if offset > 0 {
			return wdPage(0, ids[offset:end], "")
		}
		facets := board.facetsFor(applied)
		if board.mutateFacets != nil {
			facets = board.mutateFacets(applied, facets)
		}
		return wdPage(min(len(ids), wdCapTotal), ids[offset:end], facets)
	})
}

// matchingIDs returns the ids of the jobs the filter lets through.
func (board wdRemoteBoard) matchingIDs(applied map[string][]string) []string {
	remoteIDs, hasRemoteFilter := applied[wdRemoteParam]
	countryIDs, hasCountryFilter := applied[wdCountryParam]

	ids := []string{}
	for _, record := range board.records {
		if hasRemoteFilter && !(record.remote && slices.Equal(remoteIDs, []string{wdRemoteID})) {
			continue
		}
		if hasCountryFilter && !slices.ContainsFunc(record.countries, func(country string) bool {
			return slices.Contains(countryIDs, wdID(country))
		}) {
			continue
		}
		ids = append(ids, record.id)
	}
	return ids
}

// facetsFor returns the facets of a first page. The country counts follow
// the remote filter only, like the real API.
func (board wdRemoteBoard) facetsFor(applied map[string][]string) string {
	_, hasRemoteFilter := applied[wdRemoteParam]

	remoteJobs := 0
	jobsPerCountry := make([]int, len(board.countries))
	for _, record := range board.records {
		if record.remote {
			remoteJobs++
		}
		if hasRemoteFilter && !record.remote {
			continue
		}
		for i, country := range board.countries {
			if slices.Contains(record.countries, country) {
				jobsPerCountry[i]++
			}
		}
	}

	values := make([]string, len(board.countries))
	for i, country := range board.countries {
		values[i] = wdValue(country, wdID(country), jobsPerCountry[i])
	}
	facets := []string{wdFacetOf(wdCountryParam, "Country", values...)}

	remoteFacet := board.remoteFacet
	if remoteFacet == nil {
		remoteFacet = wdDefaultRemoteFacet
	}
	if text := remoteFacet(remoteJobs); text != "" {
		facets = append(facets, text)
	}
	return "[" + strings.Join(facets, ",") + "]"
}

// wdValue is one facet value; an empty id leaves "id" out.
func wdValue(descriptor, id string, count int) string {
	if id == "" {
		return fmt.Sprintf(`{"descriptor":%q,"count":%d}`, descriptor, count)
	}
	return fmt.Sprintf(`{"descriptor":%q,"id":%q,"count":%d}`, descriptor, id, count)
}

func wdFacetOf(parameter, descriptor string, values ...string) string {
	return fmt.Sprintf(`{"facetParameter":%q,"descriptor":%q,"values":[%s]}`, parameter, descriptor, strings.Join(values, ","))
}

// wdDefaultRemoteFacet is the facet "Locations" with the values "Remote" and "Example City".
func wdDefaultRemoteFacet(remoteJobs int) string { return wdRemoteFacetNamed("Remote", remoteJobs) }

func wdRemoteFacetNamed(remoteDescriptor string, remoteJobs int) string {
	return wdFacetOf(wdRemoteParam, "Locations",
		wdValue(remoteDescriptor, wdRemoteID, remoteJobs),
		wdValue(wdCityValue, wdID(wdCityValue), wdCityCount))
}

// wdNoRemoteFacet is a board without a remote value.
func wdNoRemoteFacet(int) string { return "" }

// --- checks on requests and answers ---

// wdFilterText writes appliedFacets as one line: "country=id-a,id-b locations=id-remote".
func wdFilterText(applied map[string][]string) string {
	if len(applied) == 0 {
		return wdNoFilterText
	}
	var parts []string
	for key, ids := range applied {
		parts = append(parts, key+"="+strings.Join(ids, ","))
	}
	slices.Sort(parts)
	return strings.Join(parts, " ")
}

// firstPageFilters returns the filter of every request with offset 0, sorted.
func (l *wdLog) firstPageFilters(t *testing.T) []string {
	t.Helper()
	var filters []string
	for index := range l.all() {
		body := l.listBody(t, index)
		if body.Offset == 0 {
			filters = append(filters, wdFilterText(body.AppliedFacets))
		}
	}
	slices.Sort(filters)
	return filters
}

func wdWantFirstPages(t *testing.T, log *wdLog, want ...string) {
	t.Helper()
	want = slices.Clone(want)
	slices.Sort(want)
	if got := log.firstPageFilters(t); !slices.Equal(got, want) {
		t.Errorf("first-page requests (one per query, none twice) =\n  %q\nwant\n  %q", got, want)
	}
}

func wdWantNoError(t *testing.T, fetched wdFetched) {
	t.Helper()
	if fetched.err != nil {
		t.Fatalf("Fetch: %v", fetched.err)
	}
}

// wdWantFailure checks "never a partial list": nil jobs and an error that
// contains every word in mention (ignoring case).
func wdWantFailure(t *testing.T, fetched wdFetched, mention ...string) {
	t.Helper()
	if fetched.jobs != nil || fetched.err == nil {
		t.Errorf("Fetch = %d jobs, %v; want nil jobs and an error", len(fetched.jobs), fetched.err)
		return
	}
	for _, word := range mention {
		if !strings.Contains(strings.ToLower(fetched.err.Error()), word) {
			t.Errorf("error %q does not mention %q", fetched.err, word)
		}
	}
}

func wdWantIDs(t *testing.T, jobs []Job, want []string) {
	t.Helper()
	if got := wdJobIDs(jobs); !slices.Equal(got, want) {
		t.Errorf("job ids = %v, want %v", got, want)
	}
}

// wdWantSameIDsEachOnce checks the ids as a set, each exactly once.
func wdWantSameIDsEachOnce(t *testing.T, jobs []Job, want []string) {
	t.Helper()
	got := wdJobIDs(jobs)
	seen := map[string]bool{}
	for _, id := range got {
		if seen[id] {
			t.Errorf("job %s appears twice", id)
		}
		seen[id] = true
	}
	if len(got) != len(want) {
		t.Errorf("got %d jobs, want %d", len(got), len(want))
	}
	for _, id := range want {
		if !seen[id] {
			t.Errorf("job %s is missing", id)
		}
	}
}

// --- remote query ---

// smallRemoteBoard: 5 jobs in Japan (wanted), 4 remote jobs in Kenya (not
// wanted), 3 other jobs in Kenya.
func smallRemoteBoard() wdRemoteBoard {
	return wdRemoteBoard{
		records: slices.Concat(
			wdRecords("JP", 5, false, "Japan"),
			wdRecords("RM", 4, true, "Kenya"),
			wdRecords("KE", 3, false, "Kenya"),
		),
		countries: []string{"Japan", "Kenya"},
	}
}

func TestWorkdayRemote_RemoteJobInUnwantedCountryIsReturned(t *testing.T) {
	fetched := smallRemoteBoard().fetch(t, "japan")
	wdWantNoError(t, fetched)
	wdWantIDs(t, fetched.jobs, slices.Concat(wdIDs("JP", 5), wdIDs("RM", 4)))
}

func TestWorkdayRemote_JobFoundByBothQueriesAppearsOnceAndQueryOneComesFirst(t *testing.T) {
	board := wdRemoteBoard{
		// The remote-only jobs come first on the board, to show that the order
		// is the order of the queries, not of the board.
		records: slices.Concat(
			wdRecords("RM", 3, true, "Kenya"),
			wdRecords("JP", 3, false, "Japan"),
			wdRecords("RJ", 2, true, "Japan"), // wanted country and remote: both queries find them
		),
		countries: []string{"Japan", "Kenya"},
	}
	fetched := board.fetch(t, "japan")
	wdWantNoError(t, fetched)
	wdWantIDs(t, fetched.jobs, slices.Concat(wdIDs("JP", 3), wdIDs("RJ", 2), wdIDs("RM", 3)))
}

func TestWorkdayRemote_RequestsAreCountryIdsOnlyThenRemoteIdOnly(t *testing.T) {
	// 25 remote jobs = two pages.
	board := wdRemoteBoard{
		records: slices.Concat(
			wdRecords("JP", 5, false, "Japan"),
			wdRecords("RM", 25, true, "Kenya"),
		),
		countries: []string{"Japan", "Kenya"},
	}
	fetched := board.fetch(t, "japan")
	wdWantNoError(t, fetched)

	wantRequests := []string{
		"0 none",
		"0 country=id-japan",
		"0 locations=id-remote",
		"20 locations=id-remote",
	}
	var gotRequests []string
	for index := range fetched.log.all() {
		body := fetched.log.listBody(t, index)
		gotRequests = append(gotRequests, fmt.Sprintf("%d %s", body.Offset, wdFilterText(body.AppliedFacets)))
	}
	slices.Sort(gotRequests)
	slices.Sort(wantRequests)
	if !slices.Equal(gotRequests, wantRequests) {
		t.Errorf("requests (offset filter) =\n  %q\nwant\n  %q", gotRequests, wantRequests)
	}
}

func TestWorkdayRemote_RemoteValueCostsExactlyOneMoreFirstPage(t *testing.T) {
	withRemote := smallRemoteBoard()
	withoutRemote := smallRemoteBoard()
	withoutRemote.remoteFacet = wdNoRemoteFacet

	with := withRemote.fetch(t, "japan")
	without := withoutRemote.fetch(t, "japan")
	wdWantNoError(t, with)
	wdWantNoError(t, without)

	wdWantFirstPages(t, without.log, wdNoFilterText, "country=id-japan")
	wdWantFirstPages(t, with.log, wdNoFilterText, "country=id-japan", "locations=id-remote")
	// All remote jobs fit one page, so the remote query is that one request.
	if got, want := with.log.count(), without.log.count()+1; got != want {
		t.Errorf("%d requests with a remote value, want %d (one more than without)", got, want)
	}
}

func TestWorkdayRemote_BoardWithoutRemoteValueBehavesAsBefore(t *testing.T) {
	board := smallRemoteBoard()
	board.remoteFacet = wdNoRemoteFacet

	fetched := board.fetch(t, "japan")
	wdWantNoError(t, fetched)
	wdWantIDs(t, fetched.jobs, wdIDs("JP", 5)) // the remote jobs in Kenya are not fetched
	wdWantFirstPages(t, fetched.log, wdNoFilterText, "country=id-japan")
	if n := fetched.log.count(); n != 2 {
		t.Errorf("%d requests, want 2 (no extra request without a remote value)", n)
	}
}

// --- recognising the remote value ---

func TestWorkdayRemote_WhichValueNamesCountAsRemote(t *testing.T) {
	tests := []struct {
		name       string
		descriptor string
		wantRemote bool
	}{
		// --- the name "Remote" ---
		{"exact name", "Remote", true},
		{"other case", "REMOTE", true},
		{"lower case", "remote", true},
		{"outer spaces", "  Remote ", true},
		{"outer spaces and other case", "  rEMOTE\t", true},

		// --- other names ---
		{"a longer name is not the remote value", "Remote Eligible", false},
		{"a place with remote in it is not the remote value", "City, Remote", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := smallRemoteBoard()
			board.remoteFacet = func(remoteJobs int) string { return wdRemoteFacetNamed(test.descriptor, remoteJobs) }

			fetched := board.fetch(t, "japan")
			wdWantNoError(t, fetched)
			if test.wantRemote {
				wdWantIDs(t, fetched.jobs, slices.Concat(wdIDs("JP", 5), wdIDs("RM", 4)))
				wdWantFirstPages(t, fetched.log, wdNoFilterText, "country=id-japan", "locations=id-remote")
				return
			}
			wdWantIDs(t, fetched.jobs, wdIDs("JP", 5))
			wdWantFirstPages(t, fetched.log, wdNoFilterText, "country=id-japan")
		})
	}
}

func TestWorkdayRemote_RemoteValueInsideAGroupFacetIsFound(t *testing.T) {
	board := smallRemoteBoard()
	board.remoteFacet = func(remoteJobs int) string {
		return `{"facetParameter":"locationGroup","descriptor":"Location","values":[` +
			wdDefaultRemoteFacet(remoteJobs) + `]}`
	}
	fetched := board.fetch(t, "japan")
	wdWantNoError(t, fetched)
	wdWantIDs(t, fetched.jobs, slices.Concat(wdIDs("JP", 5), wdIDs("RM", 4)))
	wdWantFirstPages(t, fetched.log, wdNoFilterText, "country=id-japan", "locations=id-remote")
}

func TestWorkdayRemote_DoubtAboutTheRemoteValueIsAnError(t *testing.T) {
	tests := []struct {
		name        string
		mention     string // what the error must say
		remoteFacet func(remoteJobs int) string
	}{
		{"two facets have a remote value", "more than one place", func(remoteJobs int) string {
			return wdDefaultRemoteFacet(remoteJobs) + "," +
				wdFacetOf("workerType", "Worker Type", wdValue("Remote", "id-remote-type", remoteJobs))
		}},
		{"two values in one facet are named Remote", "more than one place", func(remoteJobs int) string {
			return wdFacetOf(wdRemoteParam, "Locations",
				wdValue("Remote", wdRemoteID, remoteJobs),
				wdValue(" remote ", "id-remote-2", remoteJobs))
		}},
		{"the remote value has no id", "no id", func(remoteJobs int) string {
			return wdFacetOf(wdRemoteParam, "Locations",
				wdValue("Remote", "", remoteJobs),
				wdValue(wdCityValue, wdID(wdCityValue), wdCityCount))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := smallRemoteBoard()
			board.remoteFacet = test.remoteFacet
			fetched := board.fetch(t, "japan")
			wdWantFailure(t, fetched, test.mention)
			// The doubt is seen on the unfiltered first page: nothing else is asked.
			wdWantFirstPages(t, fetched.log, wdNoFilterText)
		})
	}
}

// --- no wanted country ---

func TestWorkdayRemote_NoWantedCountryButRemoteValueRunsOnlyTheRemoteQuery(t *testing.T) {
	board := wdRemoteBoard{
		records: slices.Concat(
			wdRecords("BR", 3, false, "Brazil"),
			wdRecords("RM", 4, true, "Kenya"),
		),
		countries: []string{"Brazil", "Kenya"},
	}
	fetched := board.fetch(t, "japan") // Japan is not on the board
	wdWantNoError(t, fetched)
	wdWantIDs(t, fetched.jobs, wdIDs("RM", 4))
	wdWantFirstPages(t, fetched.log, wdNoFilterText, "locations=id-remote")
}

// --- both queries empty ---

func TestWorkdayRemote_BothQueriesEmptyIsAnEmptyListNotNil(t *testing.T) {
	tests := []struct {
		name         string
		records      []wdRecord
		countries    []string
		locationKeep string
	}{
		{"no wanted country and no remote job",
			wdRecords("BR", 3, false, "Brazil"), []string{"Brazil", "Kenya"}, "japan"},
		{"a wanted country without jobs and no remote job",
			wdRecords("BR", 3, false, "Brazil"), []string{"Japan", "Brazil"}, "japan"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := wdRemoteBoard{records: test.records, countries: test.countries}
			fetched := board.fetch(t, test.locationKeep)
			if fetched.err != nil || fetched.jobs == nil || len(fetched.jobs) != 0 {
				t.Errorf("Fetch = %#v, %v; want an empty non-nil slice and no error", fetched.jobs, fetched.err)
			}
		})
	}
}

// --- sanity check of every filtered first page ---

func TestWorkdayRemote_FilteredTotalMustFitTheFacetCounts(t *testing.T) {
	// 10 jobs in Japan, 8 remote jobs in Kenya; the facets say so.
	board := func() wdRemoteBoard {
		return wdRemoteBoard{
			records: slices.Concat(
				wdRecords("JP", 10, false, "Japan"),
				wdRecords("RM", 8, true, "Kenya"),
			),
			countries: []string{"Japan", "Kenya"},
		}
	}
	onlyCountryQuery := func(applied map[string][]string) bool {
		_, hasCountry := applied[wdCountryParam]
		_, hasRemote := applied[wdRemoteParam]
		return hasCountry && !hasRemote
	}
	onlyRemoteQuery := func(applied map[string][]string) bool {
		_, hasCountry := applied[wdCountryParam]
		_, hasRemote := applied[wdRemoteParam]
		return hasRemote && !hasCountry
	}
	dropJobs := func(isThisQuery func(map[string][]string) bool, keep int) func(map[string][]string, []string) []string {
		return func(applied map[string][]string, ids []string) []string {
			if isThisQuery(applied) {
				return ids[:keep]
			}
			return ids
		}
	}
	addGhosts := func(isThisQuery func(map[string][]string) bool, extra int) func(map[string][]string, []string) []string {
		return func(applied map[string][]string, ids []string) []string {
			if isThisQuery(applied) {
				return slices.Concat(ids, wdIDs(wdGhostPrefix, extra))
			}
			return ids
		}
	}

	tests := []struct {
		name   string
		tamper func(map[string][]string, []string) []string
	}{
		{"countries query: total below the largest count", dropJobs(onlyCountryQuery, 4)},
		{"countries query: total above the sum of the counts", addGhosts(onlyCountryQuery, 6)},
		{"remote query: total below the remote count", dropJobs(onlyRemoteQuery, 3)},
		{"remote query: total above the remote count", addGhosts(onlyRemoteQuery, 4)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lying := board()
			lying.tamper = test.tamper
			wdWantFailure(t, lying.fetch(t, "japan"))
		})
	}

	t.Run("the same board without the lie is fine", func(t *testing.T) {
		fetched := board().fetch(t, "japan")
		wdWantNoError(t, fetched)
		wdWantIDs(t, fetched.jobs, slices.Concat(wdIDs("JP", 10), wdIDs("RM", 8)))
	})
}

// --- countries query at the cap ---

// countriesAtCapBoard: five wanted countries with 2200 jobs, none remote.
// Facet order Japan, Brazil, Canada, Kenya, Peru. Halves of 5: three + two.
func countriesAtCapBoard() wdRemoteBoard {
	return wdRemoteBoard{
		records: slices.Concat(
			wdRecords("JP", 600, false, "Japan"),
			wdRecords("BR", 600, false, "Brazil"),
			wdRecords("CA", 500, false, "Canada"),
			wdRecords("KE", 400, false, "Kenya"),
			wdRecords("PE", 100, false, "Peru"),
		),
		countries:   []string{"Japan", "Brazil", "Canada", "Kenya", "Peru"},
		remoteFacet: wdNoRemoteFacet,
	}
}

var wdFiveCountries = []string{"japan", "brazil", "canada", "kenya", "peru"}

func TestWorkdayRemote_CountriesQueryAtTheCapIsSplitInHalvesFirstHalfGetsTheExtraId(t *testing.T) {
	fetched := countriesAtCapBoard().fetch(t, wdFiveCountries...)
	wdWantNoError(t, fetched)

	wdWantFirstPages(t, fetched.log,
		wdNoFilterText,
		"country=id-japan,id-brazil,id-canada,id-kenya,id-peru", // at the cap: discarded
		"country=id-japan,id-brazil,id-canada",
		"country=id-kenya,id-peru",
	)
	wdWantIDs(t, fetched.jobs, slices.Concat(
		wdIDs("JP", 600), wdIDs("BR", 600), wdIDs("CA", 500), wdIDs("KE", 400), wdIDs("PE", 100)))
}

func TestWorkdayRemote_CountriesQueryIsSplitAgainWhileAHalfIsAtTheCap(t *testing.T) {
	board := wdRemoteBoard{
		records: slices.Concat(
			wdRecords("JP", 1500, false, "Japan"),
			wdRecords("BR", 600, false, "Brazil"),
			wdRecords("CA", 700, false, "Canada"),
			wdRecords("KE", 100, false, "Kenya"),
			wdRecords("PE", 20, false, "Peru"), // on the board, not wanted
		),
		countries:   []string{"Japan", "Brazil", "Canada", "Kenya", "Peru"},
		remoteFacet: wdNoRemoteFacet,
	}
	fetched := board.fetch(t, "japan", "brazil", "canada", "kenya")
	wdWantNoError(t, fetched)

	wdWantFirstPages(t, fetched.log,
		wdNoFilterText,
		"country=id-japan,id-brazil,id-canada,id-kenya", // at the cap
		"country=id-japan,id-brazil",                    // 2100: at the cap again
		"country=id-canada,id-kenya",
		"country=id-japan",
		"country=id-brazil",
	)
	wdWantIDs(t, fetched.jobs, slices.Concat(
		wdIDs("JP", 1500), wdIDs("BR", 600), wdIDs("CA", 700), wdIDs("KE", 100)))
}

func TestWorkdayRemote_JobInTwoHalvesAppearsOnce(t *testing.T) {
	// One job lives in Brazil (first half) and Canada (second half).
	shared := wdRecord{id: wdIDs(wdSharedPrefix, 1)[0], countries: []string{"Brazil", "Canada"}}
	board := wdRemoteBoard{
		records: slices.Concat(
			wdRecords("JP", 900, false, "Japan"),
			wdRecords("BR", 899, false, "Brazil"),
			[]wdRecord{shared},
			wdRecords("CA", 599, false, "Canada"),
			wdRecords("KE", 100, false, "Kenya"),
		),
		countries:   []string{"Japan", "Brazil", "Canada", "Kenya"},
		remoteFacet: wdNoRemoteFacet,
	}
	fetched := board.fetch(t, "japan", "brazil", "canada", "kenya")
	wdWantNoError(t, fetched)

	wantIDs := slices.Concat(wdIDs("JP", 900), wdIDs("BR", 899), []string{shared.id}, wdIDs("CA", 599), wdIDs("KE", 100))
	wdWantSameIDsEachOnce(t, fetched.jobs, wantIDs)
	wdWantFirstPages(t, fetched.log,
		wdNoFilterText,
		"country=id-japan,id-brazil,id-canada,id-kenya",
		"country=id-japan,id-brazil",
		"country=id-canada,id-kenya",
	)
}

func TestWorkdayRemote_OneSingleCountryAtTheCapIsAnError(t *testing.T) {
	tests := []struct {
		name    string
		records []wdRecord
		keep    []string
	}{
		{"the only wanted country is at the cap",
			slices.Concat(wdRecords("JP", 2001, false, "Japan"), wdRecords("BR", 10, false, "Brazil")),
			[]string{"japan"}},
		{"one country is still at the cap after the split",
			slices.Concat(wdRecords("JP", 2100, false, "Japan"), wdRecords("BR", 10, false, "Brazil")),
			[]string{"japan", "brazil"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := wdRemoteBoard{
				records:     test.records,
				countries:   []string{"Japan", "Brazil"},
				remoteFacet: wdNoRemoteFacet,
			}
			wdWantFailure(t, board.fetch(t, test.keep...))
		})
	}
}

// --- remote query at the cap ---

// remoteAtCapBoard: Peru is the only wanted country (3 jobs, not remote).
// Facet order Japan, Brazil, Canada, Kenya, Peru. Remote jobs per country
// are given; Kenya also has 30 jobs that are not remote, so its count on
// the unfiltered page (90) differs from its count on the remote-filtered
// page (60).
func remoteAtCapBoard(remoteJapan, remoteBrazil, remoteCanada, remoteKenya int) wdRemoteBoard {
	return wdRemoteBoard{
		records: slices.Concat(
			wdRecords("PE", 3, false, "Peru"),
			wdRecords("KN", 30, false, "Kenya"),
			wdRecords("RJ", remoteJapan, true, "Japan"),
			wdRecords("RB", remoteBrazil, true, "Brazil"),
			wdRecords("RC", remoteCanada, true, "Canada"),
			wdRecords("RK", remoteKenya, true, "Kenya"),
		),
		countries: []string{"Japan", "Brazil", "Canada", "Kenya", "Peru"},
	}
}

func TestWorkdayRemote_RemoteQueryAtTheCapIsSplitByTheCountriesOfTheRemotePage(t *testing.T) {
	// 1200 + 750 + 60 = 2010 remote jobs. Japan and Peru have none, but are halves' members.
	fetched := remoteAtCapBoard(0, 1200, 750, 60).fetch(t, "peru")
	wdWantNoError(t, fetched)

	wdWantFirstPages(t, fetched.log,
		wdNoFilterText,
		"country=id-peru",
		"locations=id-remote", // at the cap: discarded
		"country=id-japan,id-brazil,id-canada locations=id-remote",
		"country=id-kenya,id-peru locations=id-remote",
	)
	wantIDs := slices.Concat(wdIDs("PE", 3), wdIDs("RB", 1200), wdIDs("RC", 750), wdIDs("RK", 60))
	wdWantSameIDsEachOnce(t, fetched.jobs, wantIDs)
	wdWantIDs(t, fetched.jobs[:3], wdIDs("PE", 3)) // query 1 first
}

func TestWorkdayRemote_RemoteQueryIsSplitAgainWhileAHalfIsAtTheCap(t *testing.T) {
	// 1500 + 600 + 100 + 50 = 2250 remote jobs.
	fetched := remoteAtCapBoard(1500, 600, 100, 50).fetch(t, "peru")
	wdWantNoError(t, fetched)

	wdWantFirstPages(t, fetched.log,
		wdNoFilterText,
		"country=id-peru",
		"locations=id-remote",
		"country=id-japan,id-brazil,id-canada locations=id-remote", // 2200: at the cap
		"country=id-kenya,id-peru locations=id-remote",
		"country=id-japan,id-brazil locations=id-remote", // 2100: at the cap
		"country=id-canada locations=id-remote",
		"country=id-japan locations=id-remote",
		"country=id-brazil locations=id-remote",
	)
	wantIDs := slices.Concat(wdIDs("PE", 3), wdIDs("RJ", 1500), wdIDs("RB", 600), wdIDs("RC", 100), wdIDs("RK", 50))
	wdWantSameIDsEachOnce(t, fetched.jobs, wantIDs)
}

func TestWorkdayRemote_RemoteHalfLimitsComeFromTheRemotePageCounts(t *testing.T) {
	// The half {Kenya, Peru} has 60 remote jobs; its limits are Kenya's
	// remote count (60), not Kenya's unfiltered count (90).
	isKenyaHalf := func(applied map[string][]string) bool {
		_, hasRemote := applied[wdRemoteParam]
		return hasRemote && slices.Contains(applied[wdCountryParam], wdID("Kenya"))
	}
	tests := []struct {
		name   string
		tamper func(map[string][]string, []string) []string
	}{
		{"half total below the remote-page count", func(applied map[string][]string, ids []string) []string {
			if isKenyaHalf(applied) {
				return ids[:len(ids)-10]
			}
			return ids
		}},
		{"half total above the sum of the remote-page counts", func(applied map[string][]string, ids []string) []string {
			if isKenyaHalf(applied) {
				return slices.Concat(ids, wdIDs(wdGhostPrefix, 10))
			}
			return ids
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board := remoteAtCapBoard(0, 1200, 750, 60)
			board.tamper = test.tamper
			wdWantFailure(t, board.fetch(t, "peru"))
		})
	}
}

func TestWorkdayRemote_RemoteQueryAtTheCapDoubtsAreErrors(t *testing.T) {
	isRemotePage := func(applied map[string][]string) bool {
		_, hasRemote := applied[wdRemoteParam]
		_, hasCountry := applied[wdCountryParam]
		return hasRemote && !hasCountry
	}
	tests := []struct {
		name    string
		board   wdRemoteBoard
		mention []string
	}{
		{"one single country at the cap", remoteAtCapBoard(2100, 0, 0, 0), nil},
		{"the remote page has no country facet", func() wdRemoteBoard {
			board := remoteAtCapBoard(0, 1200, 750, 60)
			board.mutateFacets = func(applied map[string][]string, facets string) string {
				if isRemotePage(applied) {
					return "[]"
				}
				return facets
			}
			return board
		}(), []string{"country"}},
		{"remote jobs without country: counts sum to less than the total", func() wdRemoteBoard {
			board := remoteAtCapBoard(0, 1000, 900, 0)
			board.records = slices.Concat(board.records,
				wdRecords("NC", 101, true),           // remote, no country
				wdRecords("KF", 500, false, "Kenya")) // not remote: so the board's countries still cover its total
			return board
		}(), []string{"remote jobs"}},
		{"remote jobs without country: counts cover the capped total, but not the remote count", func() wdRemoteBoard {
			board := remoteAtCapBoard(0, 1100, 950, 0)
			board.records = slices.Concat(board.records,
				wdRecords("NC", 101, true),           // remote, no country
				wdRecords("KF", 500, false, "Kenya")) // not remote: so the board's countries still cover its total
			return board
		}(), []string{"remote jobs"}},
		{"a country of the remote page has no id", func() wdRemoteBoard {
			board := remoteAtCapBoard(0, 1200, 750, 60)
			board.mutateFacets = func(applied map[string][]string, facets string) string {
				if isRemotePage(applied) {
					return strings.Replace(facets, `"id":"id-kenya",`, "", 1)
				}
				return facets
			}
			return board
		}(), []string{"no id"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wdWantFailure(t, test.board.fetch(t, "peru"), test.mention...)
		})
	}
}

// --- never a partial list ---

func TestWorkdayRemote_AnyFailureInAnySubQueryGivesNoJobs(t *testing.T) {
	hasBoth := func(applied map[string][]string) bool {
		_, hasRemote := applied[wdRemoteParam]
		_, hasCountry := applied[wdCountryParam]
		return hasRemote && hasCountry
	}
	onlyRemote := func(applied map[string][]string) bool {
		_, hasRemote := applied[wdRemoteParam]
		_, hasCountry := applied[wdCountryParam]
		return hasRemote && !hasCountry
	}
	// Of the countries query at the cap, the half that holds Kenya.
	isKenyaHalfOfCountries := func(applied map[string][]string) bool {
		ids := applied[wdCountryParam]
		return len(applied) == 1 && slices.Contains(ids, wdID("Kenya")) && len(ids) < len(wdFiveCountries)
	}
	// Of the remote query at the cap, the half that holds Kenya.
	isKenyaHalfOfRemote := func(applied map[string][]string) bool {
		return hasBoth(applied) && slices.Contains(applied[wdCountryParam], wdID("Kenya"))
	}
	// firstJobsAgain answers a later page with jobs that the first page had.
	firstJobsAgain := func(board *wdRemoteBoard, applied map[string][]string) string {
		return wdPage(0, board.matchingIDs(applied)[:10], "")
	}

	// smallBoard: 5 jobs in Japan, 30 remote jobs in Kenya (two pages).
	smallBoard := func() wdRemoteBoard {
		return wdRemoteBoard{
			records: slices.Concat(
				wdRecords("JP", 5, false, "Japan"),
				wdRecords("RM", 30, true, "Kenya"),
			),
			countries: []string{"Japan", "Kenya"},
		}
	}

	tests := []struct {
		name  string
		build func() (board wdRemoteBoard, locationKeep []string)
		// breakAt says which request breaks and how; board is the board it belongs to.
		breakAt func(board *wdRemoteBoard, offset int, applied map[string][]string) (answer string, handled bool)
	}{
		// --- the remote query ---
		{"first page of the remote query answers 500",
			func() (wdRemoteBoard, []string) { return smallBoard(), []string{"japan"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), onlyRemote(applied) && offset == 0
			}},
		{"later page of the remote query answers 500",
			func() (wdRemoteBoard, []string) { return smallBoard(), []string{"japan"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), onlyRemote(applied) && offset == wdPageSize
			}},
		{"empty page before the end of the remote query",
			func() (wdRemoteBoard, []string) { return smallBoard(), []string{"japan"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdPage(0, nil, ""), onlyRemote(applied) && offset == wdPageSize
			}},
		{"a job repeated inside the remote query",
			func() (wdRemoteBoard, []string) { return smallBoard(), []string{"japan"} },
			func(board *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				if !onlyRemote(applied) || offset != wdPageSize {
					return "", false
				}
				return firstJobsAgain(board, applied), true
			}},

		// --- a half of the countries query ---
		{"first page of a half of the countries query answers 500",
			func() (wdRemoteBoard, []string) { return countriesAtCapBoard(), wdFiveCountries },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), isKenyaHalfOfCountries(applied) && offset == 0
			}},
		{"later page of a half of the countries query answers 500",
			func() (wdRemoteBoard, []string) { return countriesAtCapBoard(), wdFiveCountries },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), isKenyaHalfOfCountries(applied) && offset == wdPageSize
			}},
		{"empty page before the end of a half of the countries query",
			func() (wdRemoteBoard, []string) { return countriesAtCapBoard(), wdFiveCountries },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdPage(0, nil, ""), isKenyaHalfOfCountries(applied) && offset == wdPageSize
			}},

		// --- a half of the remote query ---
		{"first page of a half of the remote query answers 500",
			func() (wdRemoteBoard, []string) { return remoteAtCapBoard(0, 1200, 750, 60), []string{"peru"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), isKenyaHalfOfRemote(applied) && offset == 0
			}},
		{"later page of a half of the remote query answers 500",
			func() (wdRemoteBoard, []string) { return remoteAtCapBoard(0, 1200, 750, 60), []string{"peru"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdFail(500), isKenyaHalfOfRemote(applied) && offset == wdPageSize
			}},
		{"empty page before the end of a half of the remote query",
			func() (wdRemoteBoard, []string) { return remoteAtCapBoard(0, 1200, 750, 60), []string{"peru"} },
			func(_ *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				return wdPage(0, nil, ""), isKenyaHalfOfRemote(applied) && offset == wdPageSize
			}},
		{"a job repeated inside a half of the remote query",
			func() (wdRemoteBoard, []string) { return remoteAtCapBoard(0, 1200, 750, 60), []string{"peru"} },
			func(board *wdRemoteBoard, offset int, applied map[string][]string) (string, bool) {
				if !isKenyaHalfOfRemote(applied) || offset != wdPageSize {
					return "", false
				}
				return firstJobsAgain(board, applied), true
			}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			board, locationKeep := test.build()
			board.custom = func(offset int, applied map[string][]string) (string, bool) {
				return test.breakAt(&board, offset, applied)
			}
			wdWantFailure(t, board.fetch(t, locationKeep...))
		})
	}
}
