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
