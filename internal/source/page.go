package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"gogetjob/internal/util"
)

// This file reads a page of any website, to look for the address of a job
// board on it (issue #103, board.Resolver). The page is hostile text: it is
// only searched for addresses, never run.

const (
	maxPageLinks       = 5000 // most addresses taken from one page
	maxAddressLength   = 2000 // in bytes, of a page or a <base>: each relative link repeats it in memory
	maxPageTitleLength = 500  // in characters, as the name of a company in the web UI
	maxLinkTextLength  = 200  // in bytes, about: enough to tell a careers link
)

// PageReader reads pages of any public website.
type PageReader struct {
	httpClient   *http.Client // follows no redirect
	maxBodyBytes int64
}

// NewPageReader returns a PageReader. A nil httpClient gets one with a 10
// second timeout that reaches only public addresses (NewPublicOnlyTransport);
// maxBodyBytes <= 0 means DefaultMaxBodyBytes.
func NewPageReader(httpClient *http.Client, maxBodyBytes int64) *PageReader {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second, Transport: NewPublicOnlyTransport()}
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	followsNoRedirect := *httpClient
	followsNoRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &PageReader{httpClient: &followsNoRedirect, maxBodyBytes: maxBodyBytes}
}

// Page is what was found on one page.
type Page struct {
	URL   *url.URL   // without its fragment, which is no part of the page
	Title string     // "" = none
	Links []PageLink // in page order, at most maxPageLinks
	base  *url.URL   // what the links are relative to: URL, or the <base> of the page
	body  []byte
}

// PageLink is one address on a page: of a link, a frame or a script, or one
// that stands in the text of a script.
type PageLink struct {
	URL      *url.URL
	Text     string // of a link, cut off; "" for the others
	IsScript bool   // a script, or an address in its text
}

// Read sends one request for pageURL, after the pause of the pacer in ctx. A
// redirect is not followed: redirectTo is its target, else nil. Only https is
// asked. A body above the limit is cut off; any status but 200 is an error,
// and a 429 wraps ErrRateLimited.
func (r *PageReader) Read(ctx context.Context, pageURL *url.URL) (page Page, redirectTo *url.URL, err error) {
	if err := checkPageURL(pageURL); err != nil {
		return Page{}, nil, err
	}
	if err := WaitBeforeRequest(ctx); err != nil {
		return Page{}, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL.String(), nil)
	if err != nil {
		return Page{}, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err // without the URL, which the caller names
		}
		return Page{}, nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, r.maxBodyBytes))
		if err != nil {
			return Page{}, nil, fmt.Errorf("read body: %w", err)
		}
		withoutFragment := *pageURL
		withoutFragment.Fragment, withoutFragment.RawFragment = "", ""
		return parsePage(&withoutFragment, body), nil, nil
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		redirectTo, err := resp.Location()
		if err != nil {
			return Page{}, nil, fmt.Errorf("status %d: redirect without a target that can be read", resp.StatusCode)
		}
		return Page{}, redirectTo, nil
	case http.StatusTooManyRequests:
		return Page{}, nil, fmt.Errorf("status %d (%s): %w", resp.StatusCode, retryAfterText(resp.Header), ErrRateLimited)
	default:
		return Page{}, nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
}

// checkPageURL returns why pageURL must not be asked, nil when it may be.
func checkPageURL(pageURL *url.URL) error {
	switch {
	case pageURL.Scheme != "https":
		return fmt.Errorf("scheme %q, want https, as in https://www.example.com", pageURL.Scheme)
	case pageURL.Hostname() == "":
		return errors.New("no host, want https://host/path")
	case pageURL.User != nil:
		return errors.New("user info in the URL is not allowed")
	case len(pageURL.String()) > maxAddressLength:
		return fmt.Errorf("the address is longer than %d characters", maxAddressLength)
	}
	return nil
}

// ListJobURLs returns the job page URLs that the JSON-LD client would find
// with this page as its list: an HTML page with an ItemList, or a sitemap. A
// page that is no such list, was cut off, or lists more than jsonLDMaxJobURLs
// addresses is an error. It sends no request, so a sitemap index is an error too.
func (page Page) ListJobURLs() ([]string, error) {
	board, err := parseJSONLDSlug(page.URL.String())
	if err != nil {
		return nil, err
	}
	var listed []string
	switch {
	case xmlRootName(page.body) == "urlset":
		listed, err = urlSetLocs(page.body, 0)
	case !htmlIsComplete(page.body):
		err = errors.New("no </html> at the end of the page")
	default:
		listed, err = itemListURLs(page.body)
	}
	if err != nil {
		return nil, err
	}
	if len(listed) > jsonLDMaxJobURLs { // before each of them gets the page's address
		return nil, fmt.Errorf("%d addresses in the list, more than %d", len(listed), jsonLDMaxJobURLs)
	}
	return board.jobURLs(listed, page.URL)
}

// pageAddressAttributes finds the attributes of a tag that hold an address. A
// frame with a data-src is loaded later, by a script.
var pageAddressAttributes = regexp.MustCompile(`(?i)[\s"'/](?:href|src|data-src)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)

// scriptAddresses finds the web addresses in the text of a script.
var scriptAddresses = regexp.MustCompile(`https?://[A-Za-z0-9._~%?=&:#+/-]+`)

// scriptUnescaper undoes how a script may write the "/" and "&" of an address.
var scriptUnescaper = strings.NewReplacer(`\/`, "/", `\u002F`, "/", `\u002f`, "/", `\u0026`, "&", "&amp;", "&")

// parsePage finds the title and the addresses in body. One pass walks the
// page, so its time grows with the size only; a comment is skipped whole.
func parsePage(pageURL *url.URL, body []byte) Page {
	page := Page{URL: pageURL, base: pageURL, body: body}
	lower := asciiLower(body)
	openLink := -1 // index in page.Links of the <a> the walk is in; -1 = none
	addText := func(text []byte) {
		if openLink >= 0 && len(page.Links[openLink].Text) < maxLinkTextLength {
			page.Links[openLink].Text += string(text[:min(len(text), maxLinkTextLength)])
		}
	}
	isInSVG := false // an icon, whose <title> is not the one of the page

	for at := 0; at < len(body) && len(page.Links) < maxPageLinks; {
		// 1. The text before the next "<".
		textLength := bytes.IndexByte(body[at:], '<')
		if textLength < 0 {
			addText(body[at:])
			break
		}
		addText(body[at : at+textLength])
		at += textLength

		// 2. A comment, or a "<" that begins no tag.
		if bytes.HasPrefix(body[at:], []byte("<!--")) {
			commentLength := bytes.Index(body[at+4:], []byte("-->"))
			if commentLength < 0 {
				break
			}
			at += 4 + commentLength + 3
			continue
		}
		name := tagName(lower[at+1:])
		if name == "" {
			addText(body[at : at+1])
			at++
			continue
		}

		// 3. The tag and, of a script and the title, the text inside it.
		tagEnd := tagEndIndex(body, at+1)
		if tagEnd < 0 {
			break
		}
		tag := body[at:tagEnd]
		at = tagEnd + 1
		switch name {
		case "base":
			if page.base == pageURL { // only the first one counts
				page.setBase(tag)
			}
		case "a", "area", "iframe", "frame":
			openLink = -1
			linkCount := len(page.Links)
			page.addTagAddresses(tag, false)
			if name == "a" && len(page.Links) > linkCount {
				openLink = linkCount
			}
		case "/a":
			openLink = -1
		case "svg", "/svg":
			isInSVG = name == "svg"
		case "script":
			textEnd := textEndIndex(lower, at, "</script")
			page.addTagAddresses(tag, true)
			page.addScriptAddresses(body[at:textEnd])
			at = textEnd
		case "title":
			if page.Title == "" && !isInSVG {
				textEnd := textEndIndex(lower, at, "</title")
				page.Title = cleanPageTitle(body[at:textEnd])
				at = textEnd
			}
		}
	}

	for i := range page.Links {
		page.Links[i].Text = strings.Join(strings.Fields(html.UnescapeString(page.Links[i].Text)), " ")
	}
	return page
}

// tagName returns the name at the start of lowered, the text after a "<":
// "a", or "/a" for an end tag. "" means that no tag begins there.
func tagName(lowered []byte) string {
	end := 0
	for end < len(lowered) && (lowered[end] >= 'a' && lowered[end] <= 'z' || end == 0 && lowered[end] == '/') {
		end++
	}
	if end == len(lowered) || !bytes.ContainsRune([]byte("> /\t\r\n\f"), rune(lowered[end])) {
		return "" // also "<h1", which nothing here needs
	}
	return strings.TrimSuffix(string(lowered[:end]), "/")
}

// textEndIndex returns where endTag stands in lowered after from, or the end
// of the page.
func textEndIndex(lowered []byte, from int, endTag string) int {
	textLength := bytes.Index(lowered[from:], []byte(endTag))
	if textLength < 0 {
		return len(lowered)
	}
	return from + textLength
}

// setBase makes the address in tag, a <base>, the one that links are relative
// to. Without an address, or with one that does not parse or is too long,
// nothing changes.
func (page *Page) setBase(tag []byte) {
	if match := pageAddressAttributes.FindSubmatch(tag); match != nil {
		if base, err := page.URL.Parse(attributeAddress(match)); err == nil && len(base.String()) <= maxAddressLength {
			page.base = base
		}
	}
}

// attributeAddress returns the address in a match of pageAddressAttributes.
func attributeAddress(match [][]byte) string {
	value := string(bytes.Join(match[1:], nil)) // only one of the three is there
	return strings.TrimSpace(html.UnescapeString(value))
}

// addTagAddresses adds the addresses in the attributes of tag.
func (page *Page) addTagAddresses(tag []byte, isScript bool) {
	for _, match := range pageAddressAttributes.FindAllSubmatch(tag, maxPageLinks-len(page.Links)) {
		page.addLink(attributeAddress(match), isScript)
	}
}

// addScriptAddresses adds the addresses in the text of a script.
func (page *Page) addScriptAddresses(script []byte) {
	text := scriptUnescaper.Replace(string(script))
	for _, address := range scriptAddresses.FindAllString(text, maxPageLinks-len(page.Links)) {
		page.addLink(strings.TrimRight(address, ".:"), true) // the end of a sentence
	}
}

// addLink adds one address, relative to page.base. One that does not parse is
// left out.
func (page *Page) addLink(address string, isScript bool) {
	linkURL, err := page.base.Parse(address)
	if err != nil {
		return
	}
	page.Links = append(page.Links, PageLink{URL: linkURL, IsScript: isScript})
}

// cleanPageTitle returns the text of a title as one short line without hidden
// characters.
func cleanPageTitle(raw []byte) string {
	text := html.UnescapeString(strings.ToValidUTF8(string(raw[:min(len(raw), 10*maxPageTitleLength)]), ""))
	return strings.Join(strings.Fields(util.OneLine(text, maxPageTitleLength)), " ")
}
