package source

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// This file finds the JSON-LD in the HTML of a page. Both the list (an
// ItemList block) and the job pages (a JobPosting block) use it:
//
//	htmlIsComplete     the page reached </html>: it was not cut off
//	jsonLDBlocks       the text of every <script type="application/ld+json">
//	walkJSONLDObjects  the schema.org objects inside one block

// htmlIsComplete reports whether an HTML body reached its end: "</html>"
// (any case) in its last jsonLDHTMLTailBytes, trailing whitespace ignored.
// A server that stops sending without an error gives a cut page; it may
// have lost a JSON-LD block, so it must not count as "no job here" or as a
// whole list.
func htmlIsComplete(body []byte) bool {
	body = bytes.TrimRight(body, " \t\r\n\f")
	tail := body[max(0, len(body)-jsonLDHTMLTailBytes):]
	return bytes.Contains(asciiLower(tail), []byte("</html>"))
}

// asciiLower lowers A-Z only, so byte positions stay the same as in b.
func asciiLower(b []byte) []byte {
	lower := make([]byte, len(b))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	return lower
}

// jsonLDTypeAttr finds type="application/ld+json" among the attributes of
// a <script> tag, with double, single or no quotes, any case and any spaces.
var jsonLDTypeAttr = regexp.MustCompile(`(?i)(?:^|\s)type\s*=\s*(?:"\s*application/ld\+json\s*(?:;[^"]*)?"|'\s*application/ld\+json\s*(?:;[^']*)?'|application/ld\+json(?:\s|/|$))`)

// jsonLDBlocks returns the text of every <script type="application/ld+json">
// block of page, in page order, cleaned (cleanJSONLDBlock). Empty blocks
// are left out. HTML entities inside JSON strings stay as sent: the
// mapping decodes them per field (plainText, htmlToLines).
//
// One pass walks the page: an HTML comment is skipped whole, and so is the
// body of every <script>, so "<script" text inside either is not a block.
// An ld+json block that is never closed (a cut-off page) is an error: the
// missing part may hold the job or a part of the list.
func jsonLDBlocks(page []byte) ([][]byte, error) {
	lower := asciiLower(page)
	var blocks [][]byte
	for position := 0; position < len(page); {
		next := bytes.IndexByte(lower[position:], '<')
		if next < 0 {
			break
		}
		at := position + next

		if bytes.HasPrefix(lower[at:], []byte("<!--")) {
			end := bytes.Index(lower[at+4:], []byte("-->"))
			if end < 0 {
				return nil, errors.New("html comment never closed")
			}
			position = at + 4 + end + 3
			continue
		}
		if !isScriptOpenTag(lower[at:]) {
			position = at + 1
			continue
		}

		attributesStart := at + len("<script")
		tagEnd := tagEndIndex(page, attributesStart)
		if tagEnd < 0 {
			return nil, errors.New("script tag never closed")
		}
		isJSONLD := jsonLDTypeAttr.Match(page[attributesStart:tagEnd])
		bodyStart := tagEnd + 1
		bodyLength := bytes.Index(lower[bodyStart:], []byte("</script"))
		closeTagLength := -1
		if bodyLength >= 0 {
			closeTagLength = bytes.IndexByte(lower[bodyStart+bodyLength:], '>')
		}
		if closeTagLength < 0 {
			if isJSONLD {
				return nil, errors.New("json-ld block never closed (page cut off?)")
			}
			break // the rest of the page is script text
		}
		if isJSONLD {
			if block := cleanJSONLDBlock(page[bodyStart : bodyStart+bodyLength]); len(block) > 0 {
				blocks = append(blocks, block)
			}
		}
		position = bodyStart + bodyLength + closeTagLength + 1
	}
	return blocks, nil
}

// isScriptOpenTag reports whether lowered starts with a <script> tag (not
// "<scripts" or similar).
func isScriptOpenTag(lowered []byte) bool {
	const open = "<script"
	if !bytes.HasPrefix(lowered, []byte(open)) || len(lowered) == len(open) {
		return false
	}
	switch lowered[len(open)] {
	case '>', '/', ' ', '\t', '\n', '\r', '\f':
		return true
	}
	return false
}

// tagEndIndex returns the index of the ">" that ends the tag whose
// attributes start at from; a ">" inside a quoted value does not count.
// It returns -1 when the tag never ends.
func tagEndIndex(page []byte, from int) int {
	var quote byte
	for i := from; i < len(page); i++ {
		c := page[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			return i
		}
	}
	return -1
}

// jsonLDBlockWrappers are what some sites put around a block to hide it
// from old browsers. Longer forms come first: "/*]]>*/" before "]]>".
var (
	jsonLDBlockOpeners = [][]byte{[]byte("/*<![CDATA[*/"), []byte("//<![CDATA["), []byte("<![CDATA["), []byte("<!--")}
	jsonLDBlockClosers = [][]byte{[]byte("/*]]>*/"), []byte("//]]>"), []byte("]]>"), []byte("//-->"), []byte("-->")}
)

// cleanJSONLDBlock returns the JSON text of a block: without a BOM and
// without CDATA or comment wrappers (also nested ones), and with raw
// control bytes (a newline inside a JSON string, which some sites send)
// turned into spaces. It returns a copy: page stays as it is.
func cleanJSONLDBlock(block []byte) []byte {
	for {
		before := len(block)
		block = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(block), utf8BOM))
		block = trimFirstPrefix(block, jsonLDBlockOpeners)
		block = trimFirstSuffix(bytes.TrimSpace(block), jsonLDBlockClosers)
		if len(block) == before {
			break
		}
	}
	cleaned := make([]byte, len(block))
	for i, c := range block {
		if c < 0x20 {
			c = ' '
		}
		cleaned[i] = c
	}
	return cleaned
}

// trimFirstPrefix cuts the first of prefixes that b starts with.
func trimFirstPrefix(b []byte, prefixes [][]byte) []byte {
	for _, prefix := range prefixes {
		if bytes.HasPrefix(b, prefix) {
			return b[len(prefix):]
		}
	}
	return b
}

// trimFirstSuffix cuts the first of suffixes that b ends with.
func trimFirstSuffix(b []byte, suffixes [][]byte) []byte {
	for _, suffix := range suffixes {
		if bytes.HasSuffix(b, suffix) {
			return b[:len(b)-len(suffix)]
		}
	}
	return b
}

// jsonLDMaxDepth is how deep the walk into a block goes (objects and
// arrays both count). Real blocks use 2-3 levels. Each level decodes the
// rest of the block once, so a block nested thousands of levels deep would
// cost seconds of CPU; deeper nodes are ignored.
const jsonLDMaxDepth = 16

// jsonLDObject is one JSON object of a block, its values not decoded yet.
type jsonLDObject map[string]json.RawMessage

// hasType reports whether the object's @type (text or array) names
// typeName. "https://schema.org/JobPosting" and "schema:JobPosting" count.
func (object jsonLDObject) hasType(typeName string) bool {
	var types jsonLDTexts
	_ = json.Unmarshal(object["@type"], &types) // jsonLDTexts never fails
	for _, t := range types {
		if i := strings.LastIndexAny(t, "/:#"); i >= 0 {
			t = t[i+1:]
		}
		if t == typeName {
			return true
		}
	}
	return false
}

// walkJSONLDObjects calls visit for every object of a block where schema.org
// nodes live: the top level, the items of an array, @graph and mainEntity,
// depth first, in document order, at most jsonLDMaxDepth levels deep. It
// stops when visit returns false.
func walkJSONLDObjects(raw json.RawMessage, visit func(jsonLDObject) bool) bool {
	return walkJSONLDObjectsAt(raw, 1, visit)
}

// walkJSONLDObjectsAt is walkJSONLDObjects for a value at depth (the top of
// the block is 1). A value deeper than jsonLDMaxDepth is ignored.
func walkJSONLDObjectsAt(raw json.RawMessage, depth int, visit func(jsonLDObject) bool) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || depth > jsonLDMaxDepth {
		return true
	}
	switch raw[0] {
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return true
		}
		for _, item := range items {
			if !walkJSONLDObjectsAt(item, depth+1, visit) {
				return false
			}
		}
	case '{':
		var object jsonLDObject
		if json.Unmarshal(raw, &object) != nil {
			return true
		}
		if !visit(object) {
			return false
		}
		for _, key := range []string{"@graph", "mainEntity"} {
			if !walkJSONLDObjectsAt(object[key], depth+1, visit) {
				return false
			}
		}
	}
	return true
}
