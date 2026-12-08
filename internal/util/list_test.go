package util

import (
	"slices"
	"testing"
)

// All place names are made up.

func TestEncodeList(t *testing.T) {
	tests := map[string]struct {
		items []string
		want  string
	}{
		"nil list is an empty array, not null": {nil, `[]`},
		"empty list is an empty array":         {[]string{}, `[]`},
		"one item":                             {[]string{"Example City"}, `["Example City"]`},
		"items keep their order":               {[]string{"Other City", "Example City"}, `["Other City","Example City"]`},
		"quotes inside an item are escaped":    {[]string{`Lab "A"`}, `["Lab \"A\""]`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := EncodeList(tc.items)
			if err != nil {
				t.Fatalf("EncodeList(%q): %v", tc.items, err)
			}
			if got != tc.want {
				t.Errorf("EncodeList(%q) = %s, want %s", tc.items, got, tc.want)
			}
		})
	}
}

func TestDecodeList(t *testing.T) {
	tests := map[string]struct {
		column string
		want   []string
	}{
		"empty text (NULL column) is no items": {``, nil},
		"empty array is no items":              {`[]`, []string{}},
		"one item":                             {`["Example City"]`, []string{"Example City"}},
		"items keep their order":               {`["Other City","Example City"]`, []string{"Other City", "Example City"}},
		"escaped quotes come back":             {`["Lab \"A\""]`, []string{`Lab "A"`}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeList(tc.column)
			if err != nil {
				t.Fatalf("DecodeList(%s): %v", tc.column, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("DecodeList(%s) = %q, want %q", tc.column, got, tc.want)
			}
		})
	}
}

func TestDecodeList_BrokenTextIsAnError(t *testing.T) {
	tests := map[string]string{
		"not JSON":                `Example City`,
		"cut off while writing":   `["Example City"`,
		"an object, not an array": `{"city":"Example City"}`,
		"numbers, not strings":    `[1,2]`,
		"a misspelled null":       `nul`,
	}
	for name, column := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeList(column)
			if err == nil || got != nil {
				t.Errorf("DecodeList(%s) = %q, %v; want nil and an error", column, got, err)
			}
		})
	}
}

// What EncodeList writes, DecodeList reads back unchanged.
func TestList_RoundTrip(t *testing.T) {
	items := []string{"Example City", `Lab "A"`, "Other City"}
	column, err := EncodeList(items)
	if err != nil {
		t.Fatalf("EncodeList: %v", err)
	}
	got, err := DecodeList(column)
	if err != nil {
		t.Fatalf("DecodeList(%s): %v", column, err)
	}
	if !slices.Equal(got, items) {
		t.Errorf("round trip = %q, want %q", got, items)
	}
}
