package source

import (
	"html"
	"regexp"
	"strings"
)

// tagInside is what may stand between "<" and ">" in a tag: any mix of
// "double-quoted" values, 'single-quoted' values, and single characters
// that are not a quote or ">". A quoted value is matched whole, so a ">"
// inside it (class="[&_>_*]:min-w-0", pasted from AI chat apps) does not
// end the tag. Go's regexp (RE2) never backtracks, so this loop is safe.
const tagInside = `(?:"[^"]*"|'[^']*'|[^"'>])*`

// htmlTag matches one HTML tag: "<", tagInside, ">".
// Compiled once at program start, not on every call.
var htmlTag = regexp.MustCompile(`<` + tagInside + `>`)

// htmlToText turns Greenhouse's escaped HTML into plain text.
//
//	"&lt;p&gt;Build &amp;amp; run&lt;/p&gt;"  ->  "Build & run"
//
// Greenhouse escapes the HTML itself, so entities arrive escaped twice:
// one unescape reveals the tags, a second one decodes the text.
func htmlToText(s string) string {
	s = html.UnescapeString(s)                  // 1. "&lt;p&gt;" -> "<p>"
	s = htmlTag.ReplaceAllString(s, " ")        // 2. every tag -> one space, so words don't glue
	s = html.UnescapeString(s)                  // 3. "&amp;" -> "&"
	return strings.Join(strings.Fields(s), " ") // 4. collapse whitespace, trim ends
}

var (
	// "<li", then optional (whitespace + attributes), then ">". The
	// whitespace also keeps <link> from counting as <li>.
	htmlLI = regexp.MustCompile(`(?i)<li(?:\s` + tagInside + `)?>`)
	// A line break or a block tag, each with optional (whitespace +
	// attributes): <br>, <br/>, <br aria-hidden='true'>, <p class="x">,
	// </div>. The whitespace keeps <brx> from counting as <br>.
	htmlBlock = regexp.MustCompile(`(?i)<br(?:\s` + tagInside + `)?\s*/?>|</?(?:p|div|ul|ol|li|h[1-6]|tr|table)(?:\s` + tagInside + `)?>`)
)

// htmlToLines turns normal (escaped once) HTML, as Lever sends it, into
// plain text that keeps its lines: each block (<p>, <div>, <br>, ...) is
// its own line and each <li> becomes a "• " line.
//
//	"<ul><li>Go &amp; C++</li><li>&lt;1ms latency</li></ul>"  ->  "• Go & C++\n• <1ms latency"
//
// Unlike htmlToText it unescapes only once, AFTER removing tags: a text
// "&lt;1ms" must stay "<1ms", not be taken for the start of a tag.
func htmlToLines(s string) string {
	s = htmlLI.ReplaceAllString(s, "\n• ")  // 1. list item -> new line with a bullet
	s = htmlBlock.ReplaceAllString(s, "\n") // 2. other block tags -> new line
	s = htmlTag.ReplaceAllString(s, "")     // 3. inline tags (<b>, <span>, <a>) -> nothing
	s = html.UnescapeString(s)              // 4. "&amp;" -> "&", "&nbsp;" -> no-break space
	return cleanLines(s)
}

// cleanLines collapses the spaces inside each line (no-break spaces too)
// and drops empty lines and lone bullets.
func cleanLines(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" && line != "•" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
