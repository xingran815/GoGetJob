package util

import (
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	tests := map[string]struct {
		text     string
		maxRunes int
		want     string
	}{
		// --- short enough: unchanged ---
		"shorter text is unchanged":                               {"GPU", 4, "GPU"},
		"text of exactly maxRunes is unchanged":                   {"GPUs", 4, "GPUs"},
		"shorter text with more bytes than maxRunes is unchanged": {"€€", 4, "€€"},
		"the limit counts runes, not bytes":                       {"é€😀", 3, "é€😀"},
		"empty text stays empty":                                  {"", 4, ""},
		// --- too long: the first maxRunes runes, nothing added ---
		"longer text keeps its first runes":           {"GPU cluster", 4, "GPU "},
		"maxRunes of 1 keeps one rune":                {"GPU", 1, "G"},
		"cut after a two-byte rune":                   {"ééé", 2, "éé"},
		"cut after a three-byte rune":                 {"€€€", 2, "€€"},
		"cut after a four-byte rune":                  {"😀😀😀", 2, "😀😀"},
		"cut between runes of different byte lengths": {"aé€😀z", 3, "aé€"},
		// --- no room: empty ---
		"maxRunes of 0 gives the empty string":     {"GPU", 0, ""},
		"negative maxRunes gives the empty string": {"GPU", -1, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := Truncate(tc.text, tc.maxRunes)
			if got != tc.want {
				t.Errorf("Truncate(%q, %d) = %q, want %q", tc.text, tc.maxRunes, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Truncate(%q, %d) = %q is not valid UTF-8", tc.text, tc.maxRunes, got)
			}
		})
	}
}
