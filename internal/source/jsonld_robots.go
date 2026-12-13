package source

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The robots.txt of a job site is read for one thing: its Crawl-delay, the
// pause the site asks for between two requests (example: crawlDelayOf).
// Its Allow and Disallow rules are not read: check them by hand when
// adding a site.

// robotsUserAgent is the name this client answers to in a robots.txt: the
// product name of userAgent. A group for it wins over the group for "*".
const robotsUserAgent = "gogetjob"

// jsonLDMaxCrawlDelay is the longest Crawl-delay that is followed; a
// longer one is cut to it. One fetch has jsonLDFetchTimeout for its pages.
const jsonLDMaxCrawlDelay = 10 * time.Second

// readCrawlDelay requests /robots.txt on the board's host, after the
// worker's pause, and returns its Crawl-delay:
//
//	200 with a Crawl-delay   that delay, at most jsonLDMaxCrawlDelay
//	429                      jsonLDMaxCrawlDelay: the site asks for fewer requests; its job pages are still read
//	anything else            0: no robots.txt, or one that cannot be read or asks for none
//
// err is not nil only when ctx ended.
func (j *JSONLD) readCrawlDelay(ctx context.Context, httpClient *http.Client, board jsonLDBoard) (crawlDelay time.Duration, err error) {
	robotsURL := (&url.URL{Scheme: board.listURL.Scheme, Host: board.listURL.Host, Path: "/robots.txt"}).String()
	_ = WaitBeforeRequest(ctx) // its error is ctx's: checked below
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	statusCode, body, _, err := j.get(ctx, httpClient, robotsURL)
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.Is(err, ErrRateLimited):
		return jsonLDMaxCrawlDelay, nil
	case err != nil, statusCode != http.StatusOK:
		return 0, nil
	}
	return crawlDelayOf(body), nil
}

// crawlDelayOf returns the Crawl-delay that robotsTxt asks of this client,
// at most jsonLDMaxCrawlDelay; 0 when it asks for none.
//
// A robots.txt is a list of groups: one or more "User-agent" lines, then
// the rules for them. The group that names robotsUserAgent counts; only
// when there is none, the group for "*". The first Crawl-delay above 0 of
// the group counts: a line with 0, or with a value that is not a number,
// is skipped. Keys and names are compared without case; "#" starts a
// comment.
//
//	User-agent: otherbot     ← not this client
//	Crawl-delay: 30
//
//	User-agent: *            ← this client: 5 s
//	Crawl-delay: 5
func crawlDelayOf(robotsTxt []byte) time.Duration {
	var (
		groupAgents     []string // the User-agent names of the group being read, in lower case
		isReadingAgents bool     // the line before was a User-agent line of this group
		hasOwnGroup     bool     // a group names robotsUserAgent
		ownDelay        time.Duration
		anyAgentDelay   time.Duration // of the group for "*"
	)
	for _, line := range strings.Split(string(bytes.TrimPrefix(robotsTxt, utf8BOM)), "\n") {
		line, _, _ = strings.Cut(line, "#")
		key, value, isRule := strings.Cut(line, ":")
		if !isRule {
			continue
		}
		key, value = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)

		if key == "user-agent" {
			if !isReadingAgents {
				groupAgents = nil // a rule came before: this line starts a new group
			}
			isReadingAgents = true
			agent := strings.ToLower(value)
			groupAgents = append(groupAgents, agent)
			hasOwnGroup = hasOwnGroup || agent == robotsUserAgent
			continue
		}
		isReadingAgents = false
		if key != "crawl-delay" {
			continue
		}
		delay := crawlDelayFromSeconds(value)
		for _, agent := range groupAgents {
			switch {
			case agent == robotsUserAgent && ownDelay == 0:
				ownDelay = delay
			case agent == "*" && anyAgentDelay == 0:
				anyAgentDelay = delay
			}
		}
	}
	if hasOwnGroup {
		return ownDelay
	}
	return anyAgentDelay
}

// crawlDelayFromSeconds turns the value of a Crawl-delay line (seconds,
// "5" or "0.5") into a pause of at most jsonLDMaxCrawlDelay. A value that
// is not a number above 0 gives 0.
func crawlDelayFromSeconds(value string) time.Duration {
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	if seconds >= jsonLDMaxCrawlDelay.Seconds() {
		return jsonLDMaxCrawlDelay
	}
	return time.Duration(seconds * float64(time.Second))
}
