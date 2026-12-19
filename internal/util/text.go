package util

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
