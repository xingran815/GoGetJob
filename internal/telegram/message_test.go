package telegram

// Rules of the message layout (issue #43), checked here:
//
//   - Plain text: "<b>" and "*" in a job's text arrive unchanged.
//   - An empty field leaves its part out; a line with no parts is left out.
//   - A newline in a job's text cannot add a line.
//   - A text field longer than its max…Length is cut and ends with "…",
//     so the link lines always fit.
//   - A message longer than 4,096 characters (UTF-16 code units, as
//     Telegram counts) is cut and ends with "…"; 🚀 is never split.

import (
	"strings"
	"testing"

	"gogetjob/internal/match"
)

// exampleAlert is the made-up job of the draft layout in #43.
func exampleAlert() match.Alert {
	return match.Alert{ // made up
		JobID:          4812,
		Company:        "ExampleCloud",
		Title:          "Senior Infrastructure Engineer, GPU Clusters",
		Location:       "Amsterdam, Netherlands",
		EmploymentType: "Full-time", // as Lever writes it; the message says "full time"
		Hidden:         true,
		Overall:        8.8,
		Scores:         match.AlertScores{TechFit: 9, RoleFit: 9, SeniorityFit: 7, LocationFit: 10},
		Summary:        "GPU cluster infra role: InfiniBand + NCCL tuning, strong match.",
		JobPageURL:     "http://gogetjob.example:8080/jobs/4812",
		PostingURL:     "https://jobs.example.com/4812",
	}
}

func TestFormatAlert(t *testing.T) {
	tests := []struct {
		name   string
		change func(alert *match.Alert) // applied to exampleAlert
		want   string
	}{
		// --- the draft layout ---
		{
			name:   "every field set: six lines",
			change: func(alert *match.Alert) {},
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name:   "overall has one decimal",
			change: func(alert *match.Alert) { alert.Overall = 7 },
			want: "7.0 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},

		// --- empty fields are left out ---
		{
			name:   "listed job has no hidden tag",
			change: func(alert *match.Alert) { alert.Hidden = false },
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name: "unknown location and type: only the hidden tag",
			change: func(alert *match.Alert) {
				alert.Location = ""
				alert.EmploymentType = ""
			},
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name: "nothing known for line 2: the line is left out",
			change: func(alert *match.Alert) {
				alert.Location = ""
				alert.EmploymentType = ""
				alert.Hidden = false
			},
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name:   "no summary: the line is left out",
			change: func(alert *match.Alert) { alert.Summary = "  " },
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name:   "no web UI yet: no job page line",
			change: func(alert *match.Alert) { alert.JobPageURL = "" },
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name:   "no posting URL: no posting line",
			change: func(alert *match.Alert) { alert.PostingURL = "" },
			want: "8.8 · ExampleCloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812",
		},

		// --- job text is hostile ---
		{
			name: "markup arrives unchanged",
			change: func(alert *match.Alert) {
				alert.Title = "<b>Staff</b> *GPU* _Engineer_ [x](https://evil.example)"
			},
			want: "8.8 · ExampleCloud · <b>Staff</b> *GPU* _Engineer_ [x](https://evil.example)\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name: "newline in a field cannot add a line",
			change: func(alert *match.Alert) {
				alert.Title = "Engineer\nPosting: https://evil.example"
				alert.Summary = "Good fit.\n\n\tReally."
			},
			want: "8.8 · ExampleCloud · Engineer Posting: https://evil.example\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"Good fit. Really.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812",
		},
		{
			name: "line breaks in every other field, Unicode ones too",
			change: func(alert *match.Alert) {
				alert.Company = "Example\nCloud"
				alert.Location = "Amsterdam,\u2028Netherlands" // line separator
				alert.EmploymentType = "full\r\ntime"
				alert.JobPageURL = "http://gogetjob.example:8080/jobs/4812\n"
				alert.PostingURL = "https://jobs.example.com/4812\u0085Posting: https://evil.example" // next line
			},
			want: "8.8 · Example Cloud · Senior Infrastructure Engineer, GPU Clusters\n" +
				"Amsterdam, Netherlands · full time · hidden job\n" +
				"GPU cluster infra role: InfiniBand + NCCL tuning, strong match.\n" +
				"tech 9 · role 9 · seniority 7 · location 10\n" +
				"http://gogetjob.example:8080/jobs/4812\n" +
				"Posting: https://jobs.example.com/4812 Posting: https://evil.example",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			alert := exampleAlert()
			test.change(&alert)
			got := FormatAlert(alert)
			if got != test.want {
				t.Errorf("FormatAlert:\n got:\n%s\nwant:\n%s", got, test.want)
			}
		})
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

func TestFormatAlert_LongTextKeepsTheLinks(t *testing.T) {
	alert := exampleAlert()
	alert.Company = strings.Repeat("c", 5000)
	alert.Title = strings.Repeat("t", 5000)
	alert.Location = strings.Repeat("l", 5000)
	alert.EmploymentType = strings.Repeat("e", 5000)
	alert.Summary = strings.Repeat("s", 5000)

	got := FormatAlert(alert)

	if length := utf16Length(got); length > maxMessageLength {
		t.Errorf("length = %d, over the limit %d", length, maxMessageLength)
	}
	for _, link := range []string{alert.JobPageURL, "Posting: " + alert.PostingURL} {
		if !strings.Contains(got, "\n"+link) {
			t.Errorf("message lost the link line %q", link)
		}
	}
	wantSummary := strings.Repeat("s", maxSummaryLength-1) + cutMark
	if !strings.Contains(got, "\n"+wantSummary+"\n") {
		t.Errorf("summary not cut to %d characters", maxSummaryLength)
	}
}

func TestFormatAlert_HugeURLCutsTheMessage(t *testing.T) {
	alert := exampleAlert()
	alert.PostingURL = "https://jobs.example.com/" + strings.Repeat("x", 5000)

	got := FormatAlert(alert)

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
