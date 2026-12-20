package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The schema.org JobPosting block of a job page, and how it becomes a Job.

// firstJobPosting returns the first JobPosting of the page. found is false
// when the page has none. A block that is not valid JSON is an error, even
// after the JobPosting: the page may be cut or broken, and a wrong "no job
// here" would drop the job.
func firstJobPosting(page []byte) (posting jsonLDJobPosting, found bool, err error) {
	blocks, err := jsonLDBlocks(page)
	if err != nil {
		return posting, false, err
	}
	var postingObject json.RawMessage
	for i, block := range blocks {
		if !json.Valid(block) {
			return posting, false, fmt.Errorf("json-ld block %d is not valid json", i+1)
		}
		if postingObject != nil {
			continue // keep checking that the later blocks are valid
		}
		walkJSONLDObjects(block, func(object jsonLDObject) bool {
			if !object.hasType("JobPosting") {
				return true
			}
			postingObject, _ = json.Marshal(object)
			return false
		})
	}
	if postingObject == nil {
		return posting, false, nil
	}
	if err := json.Unmarshal(postingObject, &posting); err != nil {
		return posting, false, fmt.Errorf("decode JobPosting: %w", err)
	}
	return posting, true, nil
}

// --- Flexible JSON-LD values ---
//
// schema.org lets most values be text, a list, or an object with a name.
// These two types take any of them and never fail to decode, so one odd
// field does not lose the whole job.

// jsonLDText is one text value. A list is joined with ", "; an object
// gives its "name" (or "@value"); a number or bool gives its JSON text.
type jsonLDText string

func (text *jsonLDText) UnmarshalJSON(data []byte) error {
	*text = jsonLDText(strings.Join(jsonLDValueTexts(data), ", "))
	return nil
}

// jsonLDTexts is a list of text values; a single value is a list of one.
type jsonLDTexts []string

func (texts *jsonLDTexts) UnmarshalJSON(data []byte) error {
	*texts = jsonLDValueTexts(data)
	return nil
}

// jsonLDPlaceholder is what one site sends for a value it does not have
// ("addressRegion": "UNAVAILABLE"). A text that is only this word, in any
// case, is read as empty.
const jsonLDPlaceholder = "UNAVAILABLE"

// isBlankOrPlaceholder reports whether text says nothing: blank, or only
// the placeholder. "Unavailable until March" is a text.
func isBlankOrPlaceholder(text string) bool {
	text = strings.TrimSpace(text)
	return text == "" || strings.EqualFold(text, jsonLDPlaceholder)
}

// jsonLDValueTexts turns any JSON value into its non-empty texts. Values
// more than jsonLDMaxDepth levels deep are ignored.
func jsonLDValueTexts(data []byte) []string {
	return jsonLDValueTextsAt(data, 1)
}

// jsonLDValueTextsAt is jsonLDValueTexts for a value at depth (the value
// itself is 1). A value deeper than jsonLDMaxDepth gives nothing.
func jsonLDValueTextsAt(data []byte, depth int) []string {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || depth > jsonLDMaxDepth {
		return nil
	}
	switch data[0] {
	case '"':
		var s string
		if json.Unmarshal(data, &s) != nil || isBlankOrPlaceholder(s) {
			return nil
		}
		return []string{s}
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(data, &items) != nil {
			return nil
		}
		var texts []string
		for _, item := range items {
			texts = append(texts, jsonLDValueTextsAt(item, depth+1)...)
		}
		return texts
	case '{':
		var object jsonLDObject
		if json.Unmarshal(data, &object) != nil {
			return nil
		}
		for _, key := range []string{"name", "@value"} {
			if texts := jsonLDValueTextsAt(object[key], depth+1); len(texts) > 0 {
				return texts
			}
		}
		return nil
	case 'n': // null
		return nil
	default: // a number or a bool
		return []string{string(data)}
	}
}

// plainText decodes HTML entities ("R&amp;D") and trims. JSON-LD strings
// often carry them: the block is written by an HTML template.
func plainText(text string) string {
	return strings.TrimSpace(html.UnescapeString(text))
}

// --- Safe text for a Job ---
//
// Job text is written by the site: it goes to the database, the logs, the
// web UI and the alerts. Hidden characters are removed and each field is
// cut to a fixed number of runes; a cut text ends with "…".

// Most runes per Job field.
const (
	jsonLDMaxTitleRunes          = 300
	jsonLDMaxLocationRunes       = 1000
	jsonLDMaxNameRunes           = 300 // each office and each department
	jsonLDMaxEmploymentTypeRunes = 100
	jsonLDMaxDescriptionRunes    = 100_000
)

// cleanLineText makes a site's text safe for a one-line field: hidden
// characters removed (removeHiddenCharacters), trimmed, cut to maxRunes.
func cleanLineText(text string, maxRunes int) string {
	return cutToRunes(strings.TrimSpace(removeHiddenCharacters(text, false)), maxRunes)
}

// cleanMultilineText is cleanLineText for the description: it keeps '\n'.
func cleanMultilineText(text string, maxRunes int) string {
	return cutToRunes(strings.TrimSpace(removeHiddenCharacters(text, true)), maxRunes)
}

// isHiddenCharacter reports whether r is a control character (Unicode Cc,
// e.g. the terminal escape "\x1b[31m") or a format character (Cf, e.g.
// U+202E that reverses the text after it, or a zero-width space): both
// change how a text looks without showing themselves.
func isHiddenCharacter(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf)
}

// removeHiddenCharacters removes hidden characters (isHiddenCharacter). A
// tab or another space-like control character becomes a space, so words
// stay apart; '\n' stays when isMultiline.
func removeHiddenCharacters(text string, isMultiline bool) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' && isMultiline:
			return r
		case !isHiddenCharacter(r):
			return r
		case unicode.IsSpace(r):
			return ' '
		default:
			return -1 // dropped
		}
	}, text)
}

// cutToRunes returns text when it has at most maxRunes runes; else its
// first maxRunes-1 runes and "…". It never cuts a rune in half.
func cutToRunes(text string, maxRunes int) string {
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	kept := 0
	for index := range text { // index of each rune's first byte
		if kept == maxRunes-1 {
			return text[:index] + "…"
		}
		kept++
	}
	return text
}

// --- The JobPosting block ---

// jsonLDAddress is a schema.org PostalAddress, or a plain text address.
type jsonLDAddress struct {
	Text            string     `json:"-"`               // the address when the site sends text, not an object
	Type            jsonLDText `json:"@type"`           // "PostalAddress"
	StreetAddress   jsonLDText `json:"streetAddress"`   // kept for later analysis
	AddressLocality jsonLDText `json:"addressLocality"` // the city
	AddressRegion   jsonLDText `json:"addressRegion"`
	PostalCode      jsonLDText `json:"postalCode"`     // kept for later analysis; one site sends "UNAVAILABLE", read as empty (isBlankOrPlaceholder)
	AddressCountry  jsonLDText `json:"addressCountry"` // a code ("FR") or a name ("China"); text or {"name": ...}
}

func (address *jsonLDAddress) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		// A list of addresses: the first one is the place's address. A
		// list inside it is not an address, and following lists in lists
		// would decode the rest once per level (see jsonLDMaxDepth).
		var items []json.RawMessage
		*address = jsonLDAddress{}
		if json.Unmarshal(data, &items) != nil || len(items) == 0 {
			return nil
		}
		first := bytes.TrimSpace(items[0])
		if len(first) > 0 && first[0] == '[' {
			return nil
		}
		return address.UnmarshalJSON(first)
	}

	// plainAddress has the fields of jsonLDAddress but not this method, so
	// decoding into it does not call this method again.
	type plainAddress jsonLDAddress
	var fields plainAddress
	if json.Unmarshal(data, &fields) != nil {
		*address = jsonLDAddress{Text: strings.Join(jsonLDValueTexts(data), ", ")}
		return nil
	}
	*address = jsonLDAddress(fields)
	return nil
}

// jsonLDPlace is one place of jobLocation: a schema.org Place, or text.
type jsonLDPlace struct {
	Text    string        `json:"-"` // the place when the site sends text, not an object
	Type    jsonLDText    `json:"@type"`
	Name    jsonLDText    `json:"name"`
	Address jsonLDAddress `json:"address"`
}

// jsonLDPlaces is jobLocation: one place, a list of places, or text.
type jsonLDPlaces []jsonLDPlace

func (places *jsonLDPlaces) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	var items []json.RawMessage
	if len(data) > 0 && data[0] == '[' {
		if json.Unmarshal(data, &items) != nil {
			items = nil
		}
	} else {
		items = []json.RawMessage{data}
	}

	*places = nil
	for _, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) > 0 && item[0] == '{' {
			var place jsonLDPlace
			if json.Unmarshal(item, &place) == nil {
				*places = append(*places, place)
				continue
			}
		}
		if text := strings.Join(jsonLDValueTexts(item), ", "); text != "" {
			*places = append(*places, jsonLDPlace{Text: text})
		}
	}
	return nil
}

// jsonLDJobPosting is a schema.org JobPosting block. It has every field
// that the three sites checked on 2026-11-30 send; only some are used.
// Nested objects that are not used stay raw JSON: their shape differs
// between sites, and a wrong guess must not lose the job.
type jsonLDJobPosting struct {
	Context jsonLDText  `json:"@context"` // "https://schema.org"
	Type    jsonLDTexts `json:"@type"`    // "JobPosting"
	ID      jsonLDText  `json:"@id"`      // with the page's URL, it tells a language version of a job from another job (postingID, jsonLDCache.laterVersions)
	URL     jsonLDText  `json:"url"`      // kept, not used: one site names another path than the listed one

	Title       jsonLDText `json:"title"`       // becomes Job.Title
	Name        jsonLDText `json:"name"`        // the title when "title" is missing
	Description jsonLDText `json:"description"` // HTML; becomes Job.Description

	// Used for the description only when "description" is empty.
	Responsibilities jsonLDTexts `json:"responsibilities"` // HTML
	Qualifications   jsonLDTexts `json:"qualifications"`   // HTML
	Skills           jsonLDTexts `json:"skills"`           // one site sends "UNAVAILABLE", read as empty (isBlankOrPlaceholder)

	DatePosted           jsonLDText   `json:"datePosted"`           // "2026-11-27", or a time in several formats
	ValidThrough         jsonLDText   `json:"validThrough"`         // kept, not acted on
	EmploymentType       jsonLDText   `json:"employmentType"`       // "FULL_TIME", or a site's own word; a list is joined
	OccupationalCategory jsonLDTexts  `json:"occupationalCategory"` // becomes Job.Departments
	JobLocation          jsonLDPlaces `json:"jobLocation"`          // becomes Job.Offices
	JobLocationType      jsonLDTexts  `json:"jobLocationType"`      // "TELECOMMUTE" = remote

	ApplicantLocationRequirements json.RawMessage `json:"applicantLocationRequirements"` // kept for later analysis

	// Kept for later analysis; not used.
	Industry              jsonLDText      `json:"industry"`
	DirectApply           jsonLDText      `json:"directApply"` // true / false
	Identifier            json.RawMessage `json:"identifier"`  // {"@type":"PropertyValue","name":...,"value":...}; value is not stable on one site
	HiringOrganization    json.RawMessage `json:"hiringOrganization"`
	BaseSalary            json.RawMessage `json:"baseSalary"`
	SalaryCurrency        jsonLDText      `json:"salaryCurrency"`
	WorkHours             jsonLDText      `json:"workHours"` // one site puts a person's name here: never log or store it in fixtures
	JobBenefits           jsonLDText      `json:"jobBenefits"`
	EducationRequirements json.RawMessage `json:"educationRequirements"`
}

// toJob converts the block to our Job. Every text is cleaned and cut
// (cleanLineText). SourceJobID and URL stay empty: the page cache sets
// them from the listed URL (see jsonLDCache.jobs).
func (posting jsonLDJobPosting) toJob() Job {
	title := cleanLineText(plainText(string(posting.Title)), jsonLDMaxTitleRunes)
	if title == "" {
		title = cleanLineText(plainText(string(posting.Name)), jsonLDMaxTitleRunes)
	}

	offices := posting.officeNames()
	location := strings.Join(offices, "; ")
	isRemote := slices.ContainsFunc(posting.JobLocationType, func(locationType string) bool {
		return strings.EqualFold(strings.TrimSpace(locationType), "TELECOMMUTE")
	})
	if isRemote {
		location = appendWorkplace(location, "Remote")
	}

	var departments []string
	for _, category := range posting.OccupationalCategory {
		departments = append(departments, cleanLineText(plainText(category), jsonLDMaxNameRunes))
	}

	return Job{
		Title:          title,
		Location:       cutToRunes(location, jsonLDMaxLocationRunes), // offices are clean already
		Departments:    nonEmptyUniqueNames(departments...),
		Offices:        offices,
		Description:    cleanMultilineText(posting.description(), jsonLDMaxDescriptionRunes),
		PostedAt:       jsonLDDateInUTC(string(posting.DatePosted)),
		EmploymentType: cleanLineText(string(posting.EmploymentType), jsonLDMaxEmploymentTypeRunes),
	}
}

// jsonLDMaxPostingIDBytes is the longest "@id" that is used as a posting
// ID; it is stored in the page cache once per page.
const jsonLDMaxPostingIDBytes = 2048

// postingID returns the block's "@id" when it can help to tell two pages
// of one job from two jobs (jsonLDCache.laterVersions): an absolute URL
// (or another name with a scheme, such as "urn:uuid:..."). Any other "@id"
// gives "":
//
//	"https://jobs.example.com/job/2#posting"   →  kept: the same text on /job/2 and /job/2/fr
//	"#posting"                                 →  "": relative, so it names each page itself
func (posting jsonLDJobPosting) postingID() string {
	id := strings.TrimSpace(string(posting.ID))
	if len(id) > jsonLDMaxPostingIDBytes {
		return ""
	}
	parsed, err := url.Parse(id)
	if err != nil || !parsed.IsAbs() {
		return ""
	}
	return id
}

// officeNames returns one name per place: "locality, region, country",
// with empty parts and repeats dropped.
func (posting jsonLDJobPosting) officeNames() []string {
	var names []string
	for _, place := range posting.JobLocation {
		address := place.Address
		name := cleanOfficeParts(
			string(address.AddressLocality),
			string(address.AddressRegion),
			string(address.AddressCountry),
		)
		if name == "" {
			name = cleanOfficeParts(address.Text)
		}
		if name == "" {
			name = cleanOfficeParts(string(place.Name), place.Text)
		}
		names = append(names, name)
	}
	return nonEmptyUniqueNames(names...)
}

// cleanOfficeParts decodes HTML entities in each part and cleans it
// (cleanLineText), then joins them like the other clients
// (cleanLocationParts), at most jsonLDMaxNameRunes runes.
func cleanOfficeParts(parts ...string) string {
	for i, part := range parts {
		parts[i] = cleanLineText(plainText(part), jsonLDMaxNameRunes)
	}
	return cutToRunes(cleanLocationParts(parts), jsonLDMaxNameRunes)
}

// description is the "description" as plain lines; when that is empty,
// responsibilities, qualifications and skills, each under its name.
func (posting jsonLDJobPosting) description() string {
	if description := htmlToLines(string(posting.Description)); description != "" {
		return description
	}
	var parts []string
	for _, section := range []struct {
		heading string
		texts   []string
	}{
		{"Responsibilities", posting.Responsibilities},
		{"Qualifications", posting.Qualifications},
		{"Skills", posting.Skills},
	} {
		if body := htmlToLines(strings.Join(section.texts, "\n")); body != "" {
			parts = append(parts, section.heading+"\n"+body)
		}
	}
	return strings.Join(parts, "\n\n")
}

// jsonLDDateLayouts are the datePosted forms seen, most common first.
var jsonLDDateLayouts = []string{
	time.RFC3339Nano,                     // 2026-10-08T04:30:00.000Z
	"2006-01-02T15:04:05.999999999Z0700", // 2026-11-30T03:15:00+0000
	"2006-01-02T15:04:05.999999999",      // no zone: taken as UTC
	"2006-01-02T15:04",
	time.DateOnly, // 2026-11-27: midnight UTC
}

// jsonLDDateInUTC turns datePosted into UTC RFC 3339, like the other
// clients store PostedAt. It returns "" when the date does not parse.
func jsonLDDateInUTC(datePosted string) string {
	datePosted = strings.TrimSpace(datePosted)
	if datePosted == "" {
		return ""
	}
	for _, layout := range jsonLDDateLayouts {
		if posted, err := time.Parse(layout, datePosted); err == nil {
			return posted.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
