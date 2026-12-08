package source

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The list of a JSON-LD board is told apart by its content, not its URL:
//
//	XML <urlset>         every <loc>
//	XML <sitemapindex>   every <loc> of every child sitemap (each a <urlset>)
//	HTML page            the url of every ListItem of every schema.org ItemList
//
// Any doubt fails the fetch: a list read only in part would delist jobs.

// jsonLDURLSet is a sitemap: <urlset><url><loc>...</loc></url>...</urlset>.
// Loc is a pointer so that a missing <loc> can be told from an empty one.
type jsonLDURLSet struct {
	URLs []struct {
		Loc *string `xml:"loc"`
	} `xml:"url"`
}

// jsonLDSitemapIndex is a sitemap index: <sitemapindex><sitemap><loc>.
type jsonLDSitemapIndex struct {
	Sitemaps []struct {
		Loc *string `xml:"loc"`
	} `xml:"sitemap"`
}

// utf8BOM starts some sitemaps; encoding/xml does not skip it.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// readJobURLs reads the list of the board and returns its job page URLs:
// resolved, without "#fragment", without repeats, filtered, in list order.
// Each is https on the board's host. Relative URLs resolve against the list
// page actually reached: /careers/ → 302 /en/jobs/ with item "1" is /en/jobs/1.
func (j *JSONLD) readJobURLs(ctx context.Context, httpClient *http.Client, board jsonLDBoard) ([]string, error) {
	listURL := board.listURL.String()
	body, reachedURL, err := j.getListDocument(ctx, httpClient, listURL)
	if err != nil {
		if errors.Is(err, errNotFoundStatus) {
			return nil, fmt.Errorf("list %s: status %d: %w", listURL, http.StatusNotFound, ErrNotFound)
		}
		return nil, fmt.Errorf("list %s: %w", listURL, err)
	}

	var listed []string
	switch xmlRootName(body) {
	case "urlset":
		listed, err = urlSetLocs(body, 0)
	case "sitemapindex":
		listed, err = j.sitemapIndexLocs(ctx, httpClient, board, reachedURL, body)
	default:
		// A cut-off careers page may have lost a part of its ItemList.
		if !htmlIsComplete(body) {
			return nil, fmt.Errorf("list %s: no </html> at the end of the page (cut off, or not a sitemap or HTML page)", listURL)
		}
		listed, err = itemListURLs(body)
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", listURL, err)
	}
	return board.jobURLs(listed, reachedURL)
}

// errNotFoundStatus marks a 404 answer inside this file. The caller turns
// it into ErrNotFound for the list itself, and into a plain error for a
// child sitemap: the board exists, only a part of it is missing.
var errNotFoundStatus = errors.New("status 404")

// getListDocument requests a list document (the list or a child sitemap),
// after the worker's pause. It returns the body of a 200 answer and the URL
// that answered (after redirects); 404 wraps errNotFoundStatus and 429
// wraps ErrRateLimited (see get).
func (j *JSONLD) getListDocument(ctx context.Context, httpClient *http.Client, documentURL string) (body []byte, reachedURL *url.URL, err error) {
	if err := WaitBeforeRequest(ctx); err != nil {
		return nil, nil, err
	}
	statusCode, body, reachedURL, err := j.get(ctx, httpClient, documentURL)
	if err != nil {
		return nil, nil, err
	}
	switch statusCode {
	case http.StatusOK:
		return body, reachedURL, nil
	case http.StatusNotFound:
		return nil, nil, errNotFoundStatus
	default:
		return nil, nil, fmt.Errorf("unexpected status %d", statusCode)
	}
}

// xmlRootName returns the name of the first XML element of body, or ""
// when body does not start like XML. An HTML page gives "html" or "".
// A declared encoding does not stop it: checkSitemapEncoding reports that.
func xmlRootName(body []byte) string {
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(body, utf8BOM)))
	decoder.Strict = false // only the first element counts here
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for range 100 { // a prolog has a few tokens: <?xml?>, comments, doctype
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if start, ok := token.(xml.StartElement); ok {
			return start.Name.Local
		}
	}
	return ""
}

// xmlEncodingDeclaration finds encoding="..." in the <?xml ...?> line.
var xmlEncodingDeclaration = regexp.MustCompile(`^\s*<\?xml\b[^>]*?\bencoding\s*=\s*["']([^"']*)["']`)

// checkSitemapEncoding fails for a sitemap that declares an encoding other
// than UTF-8 or ASCII: encoding/xml reads only those, and the plain error
// would be "not a sitemap".
func checkSitemapEncoding(body []byte) error {
	match := xmlEncodingDeclaration.FindSubmatch(bytes.TrimPrefix(body, utf8BOM))
	if match == nil {
		return nil
	}
	switch encoding := strings.ToLower(strings.TrimSpace(string(match[1]))); encoding {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return nil
	default:
		return fmt.Errorf("sitemap declares encoding %s, only UTF-8 is read", quoteSiteText(string(match[1])))
	}
}

// decodeSitemap decodes a sitemap or sitemap index into v. Only UTF-8 and
// ASCII are read; encoding/xml itself knows only the label "UTF-8", so the
// other labels of these two pass through as they are.
func decodeSitemap(body []byte, v any) error {
	if err := checkSitemapEncoding(body); err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(body, utf8BOM)))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	return decoder.Decode(v)
}

// urlSetLocs returns every <loc> of a <urlset>, as sent. listedBefore is
// how many <loc>s the documents read before this one held: together they
// may hold at most jsonLDMaxListedURLs.
func urlSetLocs(body []byte, listedBefore int) ([]string, error) {
	var urlSet jsonLDURLSet
	if err := decodeSitemap(body, &urlSet); err != nil {
		return nil, fmt.Errorf("decode sitemap: %w", err)
	}
	if listed := listedBefore + len(urlSet.URLs); listed > jsonLDMaxListedURLs {
		return nil, fmt.Errorf("sitemaps list more than %d urls (%d so far): more likely a wrong slug than a board", jsonLDMaxListedURLs, listed)
	}
	locs := make([]string, 0, len(urlSet.URLs))
	for i, entry := range urlSet.URLs {
		if entry.Loc == nil || strings.TrimSpace(*entry.Loc) == "" {
			return nil, fmt.Errorf("sitemap <url> %d has no <loc>", i+1)
		}
		locs = append(locs, strings.TrimSpace(*entry.Loc))
	}
	return locs, nil
}

// sitemapIndexLocs reads every child sitemap of a <sitemapindex>, in
// order, and returns all their <loc>s. Every child must be on the board's
// host and must be a <urlset>. A relative child URL resolves against
// indexURL, the URL that answered with the index.
func (j *JSONLD) sitemapIndexLocs(ctx context.Context, httpClient *http.Client, board jsonLDBoard, indexURL *url.URL, body []byte) ([]string, error) {
	var index jsonLDSitemapIndex
	if err := decodeSitemap(body, &index); err != nil {
		return nil, fmt.Errorf("decode sitemap index: %w", err)
	}
	if len(index.Sitemaps) > jsonLDMaxChildSitemaps {
		return nil, fmt.Errorf("sitemap index has %d child sitemaps, more than %d", len(index.Sitemaps), jsonLDMaxChildSitemaps)
	}

	// Check every child URL before the first request.
	var childURLs []string
	for i, child := range index.Sitemaps {
		if child.Loc == nil || strings.TrimSpace(*child.Loc) == "" {
			return nil, fmt.Errorf("sitemap index <sitemap> %d has no <loc>", i+1)
		}
		childURL, err := resolveListedURL(indexURL, strings.TrimSpace(*child.Loc))
		if err != nil {
			return nil, fmt.Errorf("child sitemap %d: %w", i+1, err)
		}
		if !isOnBoardHost(board.listURL, childURL) {
			return nil, fmt.Errorf("child sitemap %s is not https on %s without user info", quoteSiteText(childURL.Redacted()), board.listURL.Host)
		}
		childURLs = append(childURLs, childURL.String())
	}

	var locs []string
	for _, childURL := range childURLs {
		childBody, _, err := j.getListDocument(ctx, httpClient, childURL)
		if err != nil {
			// A 404 here stays a plain error (errNotFoundStatus is not
			// ErrNotFound): the board exists.
			return nil, fmt.Errorf("child sitemap %s: %w", childURL, err)
		}
		if root := xmlRootName(childBody); root != "urlset" {
			return nil, fmt.Errorf("child sitemap %s: root element %s, want urlset", childURL, quoteSiteText(root))
		}
		childLocs, err := urlSetLocs(childBody, len(locs))
		if err != nil {
			return nil, fmt.Errorf("child sitemap %s: %w", childURL, err)
		}
		locs = append(locs, childLocs...)
	}
	return locs, nil
}

// itemListURLs returns the url of every ListItem of every schema.org
// ItemList in the JSON-LD blocks of an HTML page. A page without an
// ItemList is an error, not an empty board: it is more likely a wrong
// page (or not a list at all) than a board without jobs.
func itemListURLs(page []byte) ([]string, error) {
	var urls []string
	itemListCount := 0
	blocks, err := jsonLDBlocks(page)
	if err != nil {
		return nil, err
	}
	for i, block := range blocks {
		if !json.Valid(block) {
			// It may be the block with the ItemList: a part of the list
			// would delist the jobs of the missing part.
			return nil, fmt.Errorf("json-ld block %d is not valid json", i+1)
		}
		var listErr error
		walkJSONLDObjects(block, func(object jsonLDObject) bool {
			if !object.hasType("ItemList") {
				return true
			}
			itemListCount++
			itemURLs, err := object.itemListURLs()
			if err != nil {
				listErr = fmt.Errorf("ItemList %d: %w", itemListCount, err)
				return false
			}
			urls = append(urls, itemURLs...)
			return true
		})
		if listErr != nil {
			return nil, listErr
		}
	}
	if itemListCount == 0 {
		return nil, errors.New("not a sitemap, and no ItemList in a JSON-LD block of the page")
	}
	return urls, nil
}

// itemListURLs returns the url of every item of an ItemList object. Its
// numberOfItems, when sent, must equal the number of items.
func (object jsonLDObject) itemListURLs() ([]string, error) {
	// A missing itemListElement is a list that did not come with the page
	// (filled in by a script later?), not an empty one: an empty board
	// would delist every job. An empty one is sent as [].
	if _, sent := object["itemListElement"]; !sent {
		return nil, errors.New("no itemListElement")
	}
	items, err := jsonLDArray(object["itemListElement"])
	if err != nil {
		return nil, fmt.Errorf("itemListElement: %w", err)
	}
	if raw, sent := object["numberOfItems"]; sent {
		count, ok := jsonLDCount(raw)
		if !ok {
			return nil, fmt.Errorf("numberOfItems %s is not a number", quoteSiteText(string(raw)))
		}
		if count != len(items) {
			return nil, fmt.Errorf("numberOfItems is %d, but the list has %d items", count, len(items))
		}
	}

	urls := make([]string, 0, len(items))
	for i, item := range items {
		itemURL := listItemURL(item)
		if itemURL == "" {
			return nil, fmt.Errorf("ListItem %d has no url", i+1)
		}
		urls = append(urls, itemURL)
	}
	return urls, nil
}

// jsonLDArray reads a value that may be one item or a list of items. A
// missing value (or null) is an empty list.
func jsonLDArray(raw json.RawMessage) ([]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] != '[' {
		return []json.RawMessage{raw}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// listItemURL returns the URL of one ListItem: its "url", else its "item"
// (a URL text, or an object with "url" or "@id"). A plain text item is a
// URL too. It returns "" when there is none.
func listItemURL(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var text string
		_ = json.Unmarshal(raw, &text)
		return strings.TrimSpace(text)
	}

	var listItem struct {
		URL  jsonLDText      `json:"url"`
		Item json.RawMessage `json:"item"`
	}
	if json.Unmarshal(raw, &listItem) != nil {
		return ""
	}
	if itemURL := strings.TrimSpace(string(listItem.URL)); itemURL != "" {
		return itemURL
	}

	item := bytes.TrimSpace(listItem.Item)
	if len(item) > 0 && item[0] == '"' {
		var text string
		_ = json.Unmarshal(item, &text)
		return strings.TrimSpace(text)
	}
	var itemObject struct {
		URL jsonLDText `json:"url"`
		ID  jsonLDText `json:"@id"`
	}
	if json.Unmarshal(item, &itemObject) != nil {
		return ""
	}
	if itemURL := strings.TrimSpace(string(itemObject.URL)); itemURL != "" {
		return itemURL
	}
	return strings.TrimSpace(string(itemObject.ID))
}

// resolveListedURL parses ref against baseURL (the list page as reached)
// and cuts off its #fragment.
func resolveListedURL(baseURL *url.URL, ref string) (*url.URL, error) {
	resolved, err := baseURL.Parse(ref)
	if err != nil {
		// The parse error repeats the whole ref: keep only its reason.
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			err = parseErr.Err
		}
		return nil, fmt.Errorf("bad URL %s: %w", quoteSiteText(ref), err)
	}
	resolved.Fragment = ""
	resolved.RawFragment = ""
	return resolved, nil
}

// errFilterMatchesNothing marks a non-empty list whose URLs the filter
// all drops. Fetch decides what it means once the page cache is loaded.
var errFilterMatchesNothing = errors.New("no job page left")

// jobURLs turns the listed URLs into the job page URLs: resolved against
// baseURL (the list page as reached), without fragment and repeats, then
// filtered. Every one left must be https on the board's host without user
// info: no request ever leaves the host.
//
// A URL that cannot be parsed fails the list, unless the filter would
// drop it anyway (its text does not contain the filter): an odd non-job
// URL must not block the board.
func (board jsonLDBoard) jobURLs(listed []string, baseURL *url.URL) ([]string, error) {
	var resolvedURLs []string
	for _, ref := range listed {
		resolved, err := resolveListedURL(baseURL, ref)
		switch {
		case err != nil && board.filter != "" && !strings.Contains(ref, board.filter):
			continue
		case err != nil:
			return nil, err
		}
		resolvedURLs = append(resolvedURLs, resolved.String())
	}

	jobURLs := make([]string, 0, len(resolvedURLs)) // non-nil: an empty list is an empty board
	for _, jobURL := range uniqueInOrder(resolvedURLs) {
		if strings.Contains(jobURL, board.filter) { // "" is in every URL
			jobURLs = append(jobURLs, jobURL)
		}
	}
	// A filter that matches nothing is more likely outdated (the site
	// changed its paths) or a typo than a board without jobs: an empty
	// board would delist every job. Fetch decides (filterMatchesNothingResult).
	if board.filter != "" && len(listed) > 0 && len(jobURLs) == 0 {
		return nil, fmt.Errorf("filter matches 0 of %d urls (filter %q): %w", len(listed), board.filter, errFilterMatchesNothing)
	}
	if len(jobURLs) > jsonLDMaxJobURLs {
		return nil, fmt.Errorf("%d job URLs, more than %d", len(jobURLs), jsonLDMaxJobURLs)
	}
	for _, jobURL := range jobURLs {
		parsed, err := url.Parse(jobURL)
		if err != nil || !isOnBoardHost(board.listURL, parsed) {
			return nil, fmt.Errorf("job URL %s is not https on %s without user info", quoteSiteText(redactedURL(jobURL)), board.listURL.Host)
		}
	}
	return jobURLs, nil
}

// redactedURL hides a password in rawURL for an error message.
func redactedURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return parsed.Redacted()
}

// quoteSiteText prepares text that the site chose for an error message:
// cut to jsonLDMaxErrorTextBytes (at a rune start, then "…") and quoted
// like %q, so a control or format character shows as an escape (\u202e).
func quoteSiteText(text string) string {
	if len(text) > jsonLDMaxErrorTextBytes {
		cut := jsonLDMaxErrorTextBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return strconv.Quote(text)
}

// jsonLDCount reads a count that a site may send as a number or as text.
func jsonLDCount(raw json.RawMessage) (count int, ok bool) {
	texts := jsonLDValueTexts(raw)
	if len(texts) != 1 {
		return 0, false
	}
	count, err := strconv.Atoi(strings.TrimSpace(texts[0]))
	return count, err == nil
}

// uniqueInOrder drops repeats and keeps the first copy of each value.
func uniqueInOrder(values []string) []string {
	var kept []string
	seen := make(map[string]bool)
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			kept = append(kept, value)
		}
	}
	return slices.Clip(kept)
}
