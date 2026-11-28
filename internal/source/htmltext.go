package source

import (
	"html"
	"regexp"
	"strings"
)

// htmlTag matches one HTML tag: "<", then anything except ">", then ">".
// Compiled once at program start, not on every call.
var htmlTag = regexp.MustCompile(`<[^>]*>`)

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
	htmlLI    = regexp.MustCompile(`(?i)<li[^>]*>`)
	htmlBlock = regexp.MustCompile(`(?i)<br\s*/?>|</?(p|div|ul|ol|li|h[1-6]|tr|table)(\s[^>]*)?>`)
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
