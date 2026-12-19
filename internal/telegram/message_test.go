package telegram

// Rules of the message layout (issues #43 and #71), checked here:
//
//   - A top fit has the marker, its title on a line of its own in bold, the
//     employment type, "Fits", "Gap" and the line with the four scores, and
//     it rings. Every other alert is shorter and silent.
//   - A score without Fits and Gap (made before #71) shows its summary.
//   - The addresses are buttons. withAddressesAsText puts them into the text.
//   - Every alert has like and dislike (#73) in a row of their own.
//   - Plain text: "<b>" and "*" in a job's text arrive unchanged.
//   - An empty field leaves its part out; a line with no parts is left out.
//   - A job posted in several cities (#68) names the first 5 places, the rest
//     as "and N more".
//   - A newline in a job's text cannot add a line.
//   - A text field longer than its max…Length is cut and ends with "…",
//     so the addresses always fit.
//   - A message longer than 4,096 characters (UTF-16 code units, as
//     Telegram counts) is cut and ends with "…"; 🚀 is never split.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"gogetjob/internal/match"
)

// topFitAlert is the made-up top fit of the draft layout in #71.
func topFitAlert() match.Alert {
	return match.Alert{ // made up
		JobID:          4812,
		Company:        "ExampleChips",
		Title:          "Senior Software Engineer, GPU Communication",
		Location:       "Oslo, Norway",
		EmploymentType: "Full-time", // as Lever writes it; the message says "full time"
		Overall:        8.6,
		IsTopFit:       true,
		Scores:         match.AlertScores{TechFit: 9, RoleFit: 10, SeniorityFit: 7, LocationFit: 8}, // all different, so a mixed-up one shows
		Fits:           "MPI, C++, Linux clusters",
		Gap:            "asks for 5+ years",
		Summary:        "GPU communication role: MPI and C++, strong match.",
		JobPageURL:     "http://gogetjob.example:8080/jobs/4812",
		PostingURL:     "https://jobs.example.com/4812",
	}
}

// normalAlert is the made-up alert below the top fit limit of the draft
// layout in #71.
func normalAlert() match.Alert {
	return match.Alert{ // made up
		JobID:          4813,
		Company:        "ExampleSoft",
		Title:          "Senior Backend Engineer",
		Location:       "Amsterdam, Netherlands",
		EmploymentType: "Full-time",
		Overall:        6.5,
		Scores:         match.AlertScores{TechFit: 6, RoleFit: 6, SeniorityFit: 8, LocationFit: 7},
		Fits:           "Go, Linux",
		Gap:            "web services, not GPU or HPC",
		Summary:        "Backend role: Go services, partial match.",
		JobPageURL:     "http://gogetjob.example:8080/jobs/4813",
		PostingURL:     "https://jobs.example.com/4813",
	}
}

func TestBuildMessage_Text(t *testing.T) {
	tests := []struct {
		name   string
		alert  match.Alert
		change func(alert *match.Alert) // applied to alert; nil = no change
		want   string
	}{
		// --- the draft layout of #71 ---
		{
			name:  "top fit: marker, title on its own line, type, Fits, Gap, four scores",
			alert: topFitAlert(),
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips · Oslo, Norway · full time\n" +
				"Fits: MPI, C++, Linux clusters\n" +
				"Gap: asks for 5+ years\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:  "other alert: score and title, company and place, Gap",
			alert: normalAlert(),
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:   "overall has one decimal",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Overall = 7 },
			want: "7.0  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Gap: web services, not GPU or HPC",
		},

		// --- a score made before #71 has no Fits and no Gap ---
		{
			name:   "top fit with an old score: its summary",
			alert:  topFitAlert(),
			change: func(alert *match.Alert) { alert.Fits, alert.Gap = "", "" },
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips · Oslo, Norway · full time\n" +
				"GPU communication role: MPI and C++, strong match.\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:   "other alert with an old score: its summary",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Fits, alert.Gap = "", "" },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Backend role: Go services, partial match.",
		},

		// --- empty fields are left out ---
		{
			name:   "top fit without a gap: no Gap line",
			alert:  topFitAlert(),
			change: func(alert *match.Alert) { alert.Gap = "" },
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips · Oslo, Norway · full time\n" +
				"Fits: MPI, C++, Linux clusters\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:   "other alert without a gap: Fits, so it still says why",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Gap = " " },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Fits: Go, Linux",
		},
		{
			name:   "no Fits, no Gap, no summary: the lines are left out",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Fits, alert.Gap, alert.Summary = "", "", "  " },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands",
		},
		{
			name:   "unknown place and type: only the company",
			alert:  topFitAlert(),
			change: func(alert *match.Alert) { alert.Location, alert.EmploymentType = "", "" },
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips\n" +
				"Fits: MPI, C++, Linux clusters\n" +
				"Gap: asks for 5+ years\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},

		// --- one job in several cities (#68) ---
		{
			name:  "top fit in four cities",
			alert: topFitAlert(),
			change: func(alert *match.Alert) {
				alert.OtherLocations = []string{"Exampleby, Norway", "Sampleton", "Testville, Sweden"}
			},
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips · Oslo, Norway; Exampleby, Norway; Sampleton; Testville, Sweden · full time\n" +
				"Fits: MPI, C++, Linux clusters\n" +
				"Gap: asks for 5+ years\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:  "other alert in five cities: all five",
			alert: normalAlert(),
			change: func(alert *match.Alert) {
				alert.OtherLocations = []string{"Oslo", "Exampleby", "Sampleton", "Testville"}
			},
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands; Oslo; Exampleby; Sampleton; Testville\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:  "seven cities: five and a number",
			alert: normalAlert(),
			change: func(alert *match.Alert) {
				alert.OtherLocations = []string{"Oslo", "Exampleby", "Sampleton", "Testville", "Mockburg", "Demoford"}
			},
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands; Oslo; Exampleby; Sampleton; Testville and 2 more\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:  "two places in the best posting's location count as two",
			alert: normalAlert(),
			change: func(alert *match.Alert) {
				alert.Location, alert.OtherLocations = "Oslo; Hybrid", []string{"Exampleby", "Sampleton", "Testville", "Mockburg"}
			},
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Oslo; Hybrid; Exampleby; Sampleton; Testville and 1 more\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:   "one posting with six places: its location as it is",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Location = "Oslo; Exampleby; Sampleton; Testville; Mockburg; Demoford" },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Oslo; Exampleby; Sampleton; Testville; Mockburg; Demoford\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:  "the best posting has no place: the others are named",
			alert: normalAlert(),
			change: func(alert *match.Alert) {
				alert.Location, alert.OtherLocations = "", []string{"Oslo\nNorway", " "}
			},
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Oslo Norway\n" +
				"Gap: web services, not GPU or HPC",
		},

		// --- a hidden job is marked in both layouts ---
		{
			name:   "hidden top fit",
			alert:  topFitAlert(),
			change: func(alert *match.Alert) { alert.Hidden = true },
			want: "🟢 TOP FIT 8.6\n" +
				"Senior Software Engineer, GPU Communication\n" +
				"ExampleChips · Oslo, Norway · full time · hidden job\n" +
				"Fits: MPI, C++, Linux clusters\n" +
				"Gap: asks for 5+ years\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:   "other hidden job",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Hidden = true },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands · hidden job\n" +
				"Gap: web services, not GPU or HPC",
		},

		// --- job text is hostile ---
		{
			name:  "markup arrives unchanged",
			alert: normalAlert(),
			change: func(alert *match.Alert) {
				alert.Title = "<b>Staff</b> *GPU* _Engineer_ [x](https://evil.example)"
			},
			want: "6.5  <b>Staff</b> *GPU* _Engineer_ [x](https://evil.example)\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Gap: web services, not GPU or HPC",
		},
		{
			name:  "line breaks in every field, Unicode ones too, cannot add a line",
			alert: topFitAlert(),
			change: func(alert *match.Alert) {
				alert.Title = "Engineer\n🟢 TOP FIT 10.0"
				alert.Company = "Example\nChips"
				alert.Location = "Oslo,\u2028Norway" // line separator
				alert.EmploymentType = "full\r\ntime"
				alert.Fits = "MPI,\n\n\tC++"
				alert.Gap = "asks for\u00855+ years" // next line
			},
			want: "🟢 TOP FIT 8.6\n" +
				"Engineer 🟢 TOP FIT 10.0\n" +
				"Example Chips · Oslo, Norway · full time\n" +
				"Fits: MPI, C++\n" +
				"Gap: asks for 5+ years\n" +
				"tech 9 · role 10 · level 7 · place 8",
		},
		{
			name:   "a line break in an old summary cannot add a line",
			alert:  normalAlert(),
			change: func(alert *match.Alert) { alert.Fits, alert.Gap, alert.Summary = "", "", "Good fit.\n\n\tReally." },
			want: "6.5  Senior Backend Engineer\n" +
				"ExampleSoft · Amsterdam, Netherlands\n" +
				"Good fit. Really.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.change != nil {
				test.change(&test.alert)
			}
			if got := buildMessage(test.alert).text; got != test.want {
				t.Errorf("text:\n got:\n%s\nwant:\n%s", got, test.want)
			}
		})
	}
}

func TestBuildMessage_OnlyATopFitRings(t *testing.T) {
	if buildMessage(topFitAlert()).isSilent {
		t.Error("the top fit is silent, want it to ring")
	}
	if !buildMessage(normalAlert()).isSilent {
		t.Error("the other alert rings, want it silent")
	}
}

// boldTexts cuts the bold parts out of a message the way Telegram does:
// offset and length count UTF-16 code units.
func boldTexts(message alertMessage) []string {
	units := utf16.Encode([]rune(message.text))
	var texts []string
	for _, entity := range message.entities {
		if entity.Type == "bold" {
			texts = append(texts, string(utf16.Decode(units[entity.Offset:entity.Offset+entity.Length])))
		}
	}
	return texts
}

func TestBuildMessage_BoldCoversExactlyTheTitleOfATopFit(t *testing.T) {
	tests := []struct {
		name  string
		title string
		want  []string // the bold parts; nil = none
	}{
		{"plain title", "GPU Engineer", []string{"GPU Engineer"}},
		{"emoji in the title", "🚀 GPU Engineer 👩‍💻", []string{"🚀 GPU Engineer 👩‍💻"}},
		{"markup in the title", "<b>Staff</b> *GPU* Engineer", []string{"<b>Staff</b> *GPU* Engineer"}},
		{"umlauts in the title", "Entwickler für Größeres", []string{"Entwickler für Größeres"}},
		{"line breaks in the title", "GPU\n Engineer\n", []string{"GPU Engineer"}},
		{"the title stands elsewhere in the message too", "ExampleChips", []string{"ExampleChips"}},
		{"a title over the limit: the part that is shown", strings.Repeat("🚀", 200), []string{strings.Repeat("🚀", 149) + cutMark}},
		{"no title: nothing is bold", " ", nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			alert := topFitAlert()
			alert.Title = test.title
			message := buildMessage(alert)
			if got := boldTexts(message); !slices.Equal(got, test.want) {
				t.Errorf("bold = %q, want %q", got, test.want)
			}
			const heading = "🟢 TOP FIT 8.6\n"
			if len(message.entities) == 1 && message.entities[0].Offset != utf16Length(heading) {
				t.Errorf("bold starts at %d, want %d: right after the heading", message.entities[0].Offset, utf16Length(heading))
			}

			alert.IsTopFit = false
			if got := boldTexts(buildMessage(alert)); got != nil {
				t.Errorf("not a top fit: bold = %q, want nothing bold", got)
			}
		})
	}
}

func TestBuildMessage_Buttons(t *testing.T) {
	openPosting := messageButton{Text: "Open posting", URL: "https://jobs.example.com/4813"}
	details := messageButton{Text: "Details", URL: "http://gogetjob.example:8080/jobs/4813"}
	tests := []struct {
		name   string
		change func(alert *match.Alert)
		want   []messageButton
	}{
		{"both addresses: two buttons, the posting first", func(*match.Alert) {}, []messageButton{openPosting, details}},
		{"notify.base_url not set: no Details", func(alert *match.Alert) { alert.JobPageURL = "" }, []messageButton{openPosting}},
		{"no posting address: only Details", func(alert *match.Alert) { alert.PostingURL = " " }, []messageButton{details}},
		{"no address: no button", func(alert *match.Alert) { alert.PostingURL, alert.JobPageURL = "", "" }, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			alert := normalAlert()
			test.change(&alert)
			message := buildMessage(alert)
			if !slices.Equal(message.links, test.want) {
				t.Errorf("links = %+v, want %+v", message.links, test.want)
			}
			rows := message.buttonRows()
			if last := rows[len(rows)-1]; !slices.Equal(last, likeAndDislike(4813)) {
				t.Errorf("last row = %+v, want like and dislike", last)
			}
			if strings.Contains(message.text, "://") {
				t.Errorf("the text holds an address, want it only in a button:\n%s", message.text)
			}
		})
	}
}

// likeAndDislike is the row of an alert without an answer, as Telegram gets it.
func likeAndDislike(jobID int64) []messageButton {
	return []messageButton{
		{Text: "👍 Like", TapData: fmt.Sprintf("like:%d", jobID)},
		{Text: "👎 Not for me", TapData: fmt.Sprintf("dislike:%d", jobID)},
	}
}

func TestWithAddressesAsText(t *testing.T) {
	alert := topFitAlert()
	alert.PostingURL = "https://jobs.example.com/4812\nDetails: https://evil.example" // must not add a line
	before := buildMessage(alert)

	got := before.withAddressesAsText()

	want := before.text + "\n" +
		"Open posting: https://jobs.example.com/4812 Details: https://evil.example\n" +
		"Details: http://gogetjob.example:8080/jobs/4812"
	if got.text != want {
		t.Errorf("text:\n got:\n%s\nwant:\n%s", got.text, want)
	}
	if rows := got.buttonRows(); len(rows) != 1 || !slices.Equal(rows[0], likeAndDislike(4812)) {
		t.Errorf("buttons = %+v, want only like and dislike", rows)
	}
	if got.isSilent || !slices.Equal(boldTexts(got), []string{alert.Title}) {
		t.Errorf("silent %v, bold %q; want sound and bold as before", got.isSilent, boldTexts(got))
	}
	if !buildMessage(normalAlert()).withAddressesAsText().isSilent {
		t.Error("a silent alert rings without its buttons, want it silent")
	}
}

func TestDescribeAlert(t *testing.T) {
	wantTopFit := buildMessage(topFitAlert()).text + "\n" +
		"[ Open posting ] https://jobs.example.com/4812\n" +
		"[ Details ] http://gogetjob.example:8080/jobs/4812\n" +
		"[ 👍 Like ] [ 👎 Not for me ]\n" +
		"\n" +
		"(rings, the title is bold)"
	if got := DescribeAlert(topFitAlert()); got != wantTopFit {
		t.Errorf("top fit:\n got:\n%s\nwant:\n%s", got, wantTopFit)
	}

	alert := normalAlert()
	alert.JobPageURL = ""
	wantNormal := buildMessage(alert).text + "\n" +
		"[ Open posting ] https://jobs.example.com/4813\n" +
		"[ 👍 Like ] [ 👎 Not for me ]\n" +
		"\n" +
		"(silent, nothing is bold)"
	if got := DescribeAlert(alert); got != wantNormal {
		t.Errorf("other alert:\n got:\n%s\nwant:\n%s", got, wantNormal)
	}
}

func TestToPlainWords(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"JSON-LD upper case with underscore", "FULL_TIME", "full time"},
		{"Ashby camel case", "FullTime", "full time"},
		{"Lever hyphen", "Full-time", "full time"},
		{"already plain", "full time", "full time"},
		{"one word", "Permanent", "permanent"},
		{"umlaut stays", "Vollzeit/Teilzeit", "vollzeit/teilzeit"},
		{"empty stays empty", "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := toPlainWords(test.text); got != test.want {
				t.Errorf("toPlainWords(%q) = %q, want %q", test.text, got, test.want)
			}
		})
	}
}

func TestBuildMessage_LongTextKeepsTheAddresses(t *testing.T) {
	alert := topFitAlert()
	alert.Company = strings.Repeat("c", 5000)
	alert.Title = strings.Repeat("t", 5000)
	alert.Location = strings.Repeat("l", 5000)
	alert.OtherLocations = slices.Repeat([]string{alert.Location}, 9)
	alert.EmploymentType = strings.Repeat("e", 5000)
	alert.Fits = strings.Repeat("f", 5000)
	alert.Gap = strings.Repeat("g", 5000)

	got := buildMessage(alert).withAddressesAsText().text

	if length := utf16Length(got); length > maxMessageLength {
		t.Errorf("length = %d, over the limit %d", length, maxMessageLength)
	}
	for _, line := range []string{
		"Fits: " + strings.Repeat("f", maxReasonLength-1) + cutMark,
		"Gap: " + strings.Repeat("g", maxReasonLength-1) + cutMark,
		"Open posting: " + alert.PostingURL,
		"Details: " + alert.JobPageURL,
	} {
		if !strings.Contains(got+"\n", "\n"+line+"\n") {
			t.Errorf("the message lacks the line %q", line)
		}
	}

	alert.Fits, alert.Gap, alert.Summary = "", "", strings.Repeat("s", 5000)
	wantSummary := strings.Repeat("s", maxSummaryLength-1) + cutMark
	if got := buildMessage(alert).text; !strings.Contains(got, "\n"+wantSummary+"\n") {
		t.Errorf("summary not cut to %d characters", maxSummaryLength)
	}
}

func TestWithAddressesAsText_HugeURLCutsTheMessage(t *testing.T) {
	alert := normalAlert()
	alert.PostingURL = "https://jobs.example.com/" + strings.Repeat("x", 5000)

	got := buildMessage(alert).withAddressesAsText().text

	if length := utf16Length(got); length != maxMessageLength {
		t.Errorf("length = %d, want %d", length, maxMessageLength)
	}
	if !strings.HasSuffix(got, cutMark) {
		t.Errorf("message does not end with %q: ...%q", cutMark, lastRunes(got, 20))
	}
}

func TestCutToLength(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		// --- fits: unchanged ---
		{"short text unchanged", "hello", "hello"},
		{"exactly at the limit unchanged", strings.Repeat("a", 4096), strings.Repeat("a", 4096)},
		{"emoji count as 2: 2048 emoji fit", strings.Repeat("🚀", 2048), strings.Repeat("🚀", 2048)},

		// --- too long: cut, then "…" ---
		{"one over the limit is cut", strings.Repeat("a", 4097), strings.Repeat("a", 4095) + "…"},
		{"umlauts count as 1", strings.Repeat("ä", 4097), strings.Repeat("ä", 4095) + "…"},
		{"emoji is never split", strings.Repeat("🚀", 2049), strings.Repeat("🚀", 2047) + "…"},
		{"emoji that does not fit whole is dropped", "a" + strings.Repeat("🚀", 2048), "a" + strings.Repeat("🚀", 2047) + "…"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := cutToLength(test.text, maxMessageLength)
			if got != test.want {
				t.Errorf("cutToLength: got %d units ending %q, want %d units ending %q",
					utf16Length(got), lastRunes(got, 3), utf16Length(test.want), lastRunes(test.want, 3))
			}
			if utf16Length(got) > maxMessageLength {
				t.Errorf("got %d units, over the limit %d", utf16Length(got), maxMessageLength)
			}
		})
	}
}

// lastRunes returns the last n characters of text, for short error messages.
func lastRunes(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[len(runes)-n:])
}
