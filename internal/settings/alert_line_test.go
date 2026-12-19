package settings

import (
	"os"
	"strings"
	"testing"
)

func TestSetAlertLine(t *testing.T) {
	defaults := AlertLine{MinOverall: 6, TopOverall: 8}
	tests := []struct {
		name     string
		config   string
		from, to AlertLine
		want     string
	}{
		{"value replaced, comments stay",
			"# top\nnotify:\n  # my line\n  min_overall: 6.0  # ok\n  max_per_run: 5\nserve:\n  addr: 127.0.0.1:1\n",
			defaults, AlertLine{6.5, 8},
			"# top\nnotify:\n  # my line\n  min_overall: 6.5  # ok\n  max_per_run: 5\nserve:\n  addr: 127.0.0.1:1\n"},
		{"both values", "notify:\n  min_overall: 6\n  top_overall: 8\n", defaults, AlertLine{5, 9.25},
			"notify:\n  min_overall: 5\n  top_overall: 9.25\n"},
		{"unset key gets a line in the block", "notify:\n    max_per_run: 5 # few\n", defaults, AlertLine{7, 8.5},
			"notify:\n    min_overall: 7\n    top_overall: 8.5\n    max_per_run: 5 # few\n"},
		{"block with comments only", "notify:\n  # min_overall: 6.0\n\nserve:\n", defaults, AlertLine{7, 8},
			"notify:\n  min_overall: 7\n  # min_overall: 6.0\n\nserve:\n"},
		{"no notify block, no line break at the end", "poll:\n  fetch_timeout: 8s", defaults, AlertLine{7, 8},
			"poll:\n  fetch_timeout: 8s\nnotify:\n  min_overall: 7\n"},
		{"notify: is the whole file", "notify:", defaults, AlertLine{7, 8}, "notify:\n  min_overall: 7\n"},
		{"empty file", "", defaults, AlertLine{7, 9}, "notify:\n  min_overall: 7\n  top_overall: 9\n"},
		{"only comments", "# nothing set\n", defaults, AlertLine{7, 8}, "# nothing set\nnotify:\n  min_overall: 7\n"},
		{"flow style, after a letter of two bytes", "notify: {base_url: é, min_overall: 6}\n", defaults, AlertLine{7, 8},
			"notify: {base_url: é, min_overall: 7}\n"},
		{"nothing changed", "notify: # x\n", defaults, defaults, "notify: # x\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := SetAlertLine(test.config, test.from, test.to)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, test.want)
			}
		})
	}
}

// A config.yaml the page cannot change safely is left to the owner.
func TestSetAlertLine_RefusesWhatItCannotChangeSafely(t *testing.T) {
	for name, config := range map[string]string{
		"anchor before the value":            "notify:\n  min_overall: &line 6.0\n",
		"key missing in a flow-style block":  "notify: {max_per_run: 5}\n",
		"the whole file in flow style":       "{poll: {workers_per_ats: 2}}\n",
		"another setting repeats the anchor": "notify: &n\n  max_per_run: 5\nother: *n\n",
		"broken YAML":                        "notify: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := SetAlertLine(config, AlertLine{6, 8}, AlertLine{7, 8})
			if err == nil {
				t.Errorf("no error; the new text is:\n%s", got)
			}
		})
	}
}

// The config.yaml of the repository is the one the owner started from.
func TestSetAlertLine_ConfigOfTheRepository(t *testing.T) {
	data, err := os.ReadFile("../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	got, err := SetAlertLine(string(data), AlertLine{6, 8}, AlertLine{6.5, 8.5})
	if err != nil {
		t.Fatal(err)
	}
	changes := showChanges(DiffLines(string(data), got))
	if strings.Contains(changes, "-") || strings.Count(changes, "+") != 2 {
		t.Errorf("changed lines: %s; want two added ones", changes)
	}
}
