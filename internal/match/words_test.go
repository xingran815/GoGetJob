package match

// Tests for the small text helpers of decide: how a string is cut into
// words, and how a location is cut into parts.

import (
	"slices"
	"testing"
)

func TestSplitWords(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"lower-cases", "Remote EMEA", []string{"remote", "emea"}},
		{"digits and symbols separate words", "Remote - US (1)", []string{"remote", "us"}},
		{"ampersand separates words", "G&A", []string{"g", "a"}},
		{"non-ASCII letter stays inside the word", "Québec City, QC", []string{"québec", "city", "qc"}},
		{"empty string", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitWords(tt.in); !slices.Equal(got, tt.want) {
				t.Errorf("splitWords(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSplitLocationParts(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"semicolon", "Remote; Remote - Europe", []string{"remote", " remote - europe"}},
		{"slash", "New York, NY / Dallas, TX", []string{"new york, ny ", " dallas, tx"}},
		{"or, lower case", "Chicago, IL or Remote", []string{"chicago, il", "remote"}},
		{"or, upper case", "Chicago, IL OR Remote", []string{"chicago, il", "remote"}},
		{"or inside a word does not split", "Portland, Oregon", []string{"portland, oregon"}},
		{"comma does not split", "Amsterdam, Netherlands", []string{"amsterdam, netherlands"}},
		{"empty location is one empty part", "", []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitLocationParts(tt.in); !slices.Equal(got, tt.want) {
				t.Errorf("splitLocationParts(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
