package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"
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

// jsonLDValueTexts turns any JSON value into its non-empty texts.
func jsonLDValueTexts(data []byte) []string {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	switch data[0] {
	case '"':
		var s string
		if json.Unmarshal(data, &s) != nil || strings.TrimSpace(s) == "" {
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
			texts = append(texts, jsonLDValueTexts(item)...)
		}
		return texts
	case '{':
		var object jsonLDObject
		if json.Unmarshal(data, &object) != nil {
			return nil
		}
		for _, key := range []string{"name", "@value"} {
			if texts := jsonLDValueTexts(object[key]); len(texts) > 0 {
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

// --- The JobPosting block ---

// jsonLDAddress is a schema.org PostalAddress, or a plain text address.
type jsonLDAddress struct {
	Text            string     // the address when the site sends text, not an object
	Type            jsonLDText // "PostalAddress"
	StreetAddress   jsonLDText // kept for later analysis
	AddressLocality jsonLDText // the city
	AddressRegion   jsonLDText
	PostalCode      jsonLDText // kept for later analysis; "UNAVAILABLE" on one site
	AddressCountry  jsonLDText // a code ("FR") or a name ("China"); text or {"name": ...}
}

func (address *jsonLDAddress) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		// A list of addresses: the first one is the place's address.
		var items []json.RawMessage
		*address = jsonLDAddress{}
		if json.Unmarshal(data, &items) != nil || len(items) == 0 {
			return nil
		}
		return address.UnmarshalJSON(items[0])
	}

	var fields struct {
		Type            jsonLDText `json:"@type"`
		StreetAddress   jsonLDText `json:"streetAddress"`
		AddressLocality jsonLDText `json:"addressLocality"`
		AddressRegion   jsonLDText `json:"addressRegion"`
		PostalCode      jsonLDText `json:"postalCode"`
		AddressCountry  jsonLDText `json:"addressCountry"`
	}
	if json.Unmarshal(data, &fields) != nil {
		*address = jsonLDAddress{Text: strings.Join(jsonLDValueTexts(data), ", ")}
		return nil
	}
	*address = jsonLDAddress{
		Type:            fields.Type,
		StreetAddress:   fields.StreetAddress,
		AddressLocality: fields.AddressLocality,
		AddressRegion:   fields.AddressRegion,
		PostalCode:      fields.PostalCode,
		AddressCountry:  fields.AddressCountry,
	}
	return nil
}

// jsonLDPlace is one place of jobLocation: a schema.org Place, or text.
type jsonLDPlace struct {
	Text    string // the place when the site sends text, not an object
	Type    jsonLDText
	Name    jsonLDText
	Address jsonLDAddress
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
			var fields struct {
				Type    jsonLDText    `json:"@type"`
				Name    jsonLDText    `json:"name"`
				Address jsonLDAddress `json:"address"`
			}
			if json.Unmarshal(item, &fields) == nil {
				*places = append(*places, jsonLDPlace{Type: fields.Type, Name: fields.Name, Address: fields.Address})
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
	ID      jsonLDText  `json:"@id"`      // kept for later analysis
	URL     jsonLDText  `json:"url"`      // kept, not used: one site names another path than the listed one

	Title       jsonLDText `json:"title"`       // becomes Job.Title
	Name        jsonLDText `json:"name"`        // the title when "title" is missing
	Description jsonLDText `json:"description"` // HTML; becomes Job.Description

	// Used for the description only when "description" is empty.
	Responsibilities jsonLDTexts `json:"responsibilities"` // HTML
	Qualifications   jsonLDTexts `json:"qualifications"`   // HTML
	Skills           jsonLDTexts `json:"skills"`           // "UNAVAILABLE" on one site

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

// toJob converts the block to our Job. SourceJobID and URL stay empty:
// the page cache sets them from the listed URL (see jsonLDCache.jobs).
func (posting jsonLDJobPosting) toJob() Job {
	title := plainText(string(posting.Title))
	if title == "" {
		title = plainText(string(posting.Name))
	}

	offices := posting.officeNames()
	location := strings.Join(offices, "; ")
	for _, locationType := range posting.JobLocationType {
		if strings.EqualFold(strings.TrimSpace(locationType), "TELECOMMUTE") {
			location = appendWorkplace(location, "Remote")
		}
	}

	var departments []string
	for _, category := range posting.OccupationalCategory {
		departments = append(departments, plainText(category))
	}

	return Job{
		Title:          title,
		Location:       location,
		Departments:    nonEmptyUniqueNames(departments...),
		Offices:        offices,
		Description:    posting.description(),
		PostedAt:       jsonLDDateInUTC(string(posting.DatePosted)),
		EmploymentType: strings.TrimSpace(string(posting.EmploymentType)),
	}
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

// cleanOfficeParts decodes HTML entities in each part, then joins them
// like the other clients (cleanLocationParts).
func cleanOfficeParts(parts ...string) string {
	for i, part := range parts {
		parts[i] = plainText(part)
	}
	return cleanLocationParts(parts)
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
