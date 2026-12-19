package settings

import "strings"

// maxComparedPairs limits the table of DiffLines: 4 million pairs are a text
// of 2000 changed lines against another one.
const maxComparedPairs = 4_000_000

// ChangedLine is one line that only one of two texts has.
type ChangedLine struct {
	IsAdded bool // only in the new text; else only in the old one
	Number  int  // in the text that has it, from 1
	Text    string
}

// DiffLines returns the lines that differ between two texts, in order, with
// as few changes as possible. Two texts that differ only in the line break at
// their end have no changed line.
func DiffLines(oldText, newText string) []ChangedLine {
	oldLines, newLines := splitLines(oldText), splitLines(newText)

	// 1. The same start and the same end need no table.
	start := 0
	for start < len(oldLines) && start < len(newLines) && oldLines[start] == newLines[start] {
		start++
	}
	oldEnd, newEnd := len(oldLines), len(newLines)
	for oldEnd > start && newEnd > start && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	// 2. Between them, walk along the longest common subsequence.
	oldMiddle, newMiddle := oldLines[start:oldEnd], newLines[start:newEnd]
	common := countCommonLines(oldMiddle, newMiddle)
	var changes []ChangedLine
	i, j := 0, 0
	for i < len(oldMiddle) || j < len(newMiddle) {
		switch {
		case common != nil && i < len(oldMiddle) && j < len(newMiddle) && oldMiddle[i] == newMiddle[j]:
			i++
			j++
		case i < len(oldMiddle) && (j == len(newMiddle) || common == nil || common[i+1][j] >= common[i][j+1]):
			changes = append(changes, ChangedLine{Number: start + i + 1, Text: oldMiddle[i]})
			i++
		default:
			changes = append(changes, ChangedLine{IsAdded: true, Number: start + j + 1, Text: newMiddle[j]})
			j++
		}
	}
	return changes
}

// countCommonLines returns a table: [i][j] is how many lines oldLines[i:] and
// newLines[j:] have in common, in order. nil = the texts are too long for it;
// then every line counts as changed.
func countCommonLines(oldLines, newLines []string) [][]int32 {
	if len(oldLines)*len(newLines) > maxComparedPairs {
		return nil
	}
	common := make([][]int32, len(oldLines)+1)
	for i := range common {
		common[i] = make([]int32, len(newLines)+1)
	}
	for i := len(oldLines) - 1; i >= 0; i-- {
		for j := len(newLines) - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	return common
}

// splitLines cuts text into its lines; "" has none.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}
