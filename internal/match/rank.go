package match

// The rank of a waiting job (#40): the scoring stage takes the highest
// ranks first, so the daily cap goes to the likely matches.

import "slices"

// rankJob counts the entries of boostWords that a job's title or departments
// contain: whole words, any case, like the pre-filter's lists. An entry
// counts once, however often the job says it; an entry listed twice counts
// twice. Digits are not letters: "h100" reads as "h".
//
//	boost "zorb", "quasar" · title "Zorb Quasar Engineer" → 2
func rankJob(title string, departments, boostWords []string) int {
	// The title and each department apart: a phrase never spans two of them.
	wordsPerText := [][]string{splitWords(title)}
	for _, department := range departments {
		wordsPerText = append(wordsPerText, splitWords(department))
	}

	rank := 0
	for _, boostWord := range boostWords {
		isInText := func(words []string) bool { return hasPhrase(words, boostWord) }
		if slices.ContainsFunc(wordsPerText, isInText) {
			rank++
		}
	}
	return rank
}
