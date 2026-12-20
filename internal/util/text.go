package util

import (
	"strings"
	"unicode"
)

// OneLine makes an error text that a site may have written in part safe to
// store and to print: control and format characters (a line break, a terminal
// escape code) become spaces, and Truncate cuts it to maxRunes.
func OneLine(text string, maxRunes int) string {
	return Truncate(strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return ' '
		}
		return r
	}, text), maxRunes)
}

// Truncate cuts text to its first maxRunes runes (Unicode characters) and
// adds nothing, no "...". A text that is short enough comes back unchanged;
// a maxRunes of 0 or less gives the empty string.
//
//	Truncate("10 €/h", 4) → "10 €"
func Truncate(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}

	runeCount := 0
	// Ranging over a string steps from rune to rune, so byteIndex is always
	// the start of a rune and the cut never splits one.
	for byteIndex := range text {
		if runeCount == maxRunes {
			return text[:byteIndex]
		}
		runeCount++
	}
	return text
}
