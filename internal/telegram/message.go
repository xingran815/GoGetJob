// Package telegram sends job alerts to the owner's phone through a Telegram
// bot (issues #43 and #71). The notify stage (#41, match.RunNotify) decides which job
// gets an alert; this package only turns one match.Alert into a message and
// sends it.
package telegram

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"gogetjob/internal/match"
)

// maxMessageLength is Telegram's limit for one message: 4,096 characters,
// counted as UTF-16 code units (an emoji like 🚀 counts as 2).
const maxMessageLength = 4096

// cutMark ends a text that was cut (cutToLength).
const cutMark = "…"

// The longest each text field may be, in the same units as
// maxMessageLength. Together they stay far below it, so a long title or
// reason is cut, not the addresses at the end of a message without buttons
// (withAddressesAsText). URLs are never cut: a cut URL is a broken link.
const (
	maxCompanyLength        = 200
	maxTitleLength          = 300
	maxLocationLength       = 200 // one posting: its location; several postings: each place, see maxPlaces
	maxEmploymentTypeLength = 100
	maxReasonLength         = 300  // Fits and Gap: the scorer writes a few words, at most about 60 characters
	maxSummaryLength        = 1000 // the scorer writes 1–2 lines, about 200
)

// partSeparator joins the parts of one line, e.g. "Acme · Oslo, Norway".
const partSeparator = " · "

// maxPlaces is how many places of a job in several cities the message names.
const maxPlaces = 5

// hiddenTag marks a job the company took off its public board
// (jobs.is_listed = 0). It is still open; see docs/design.md.
const hiddenTag = "hidden job"

// topFitMarker starts the message of a top fit (Alert.IsTopFit).
const topFitMarker = "🟢 TOP FIT"

// alertMessage is one alert as Telegram gets it.
type alertMessage struct {
	text     string            // plain text (no parse_mode), so "<b>" or "*" in a job's text arrive as they are
	entities []messageEntity   // the bold title of a top fit; nil = nothing is bold
	links    []messageButton   // the first row of buttons: the addresses; nil = none
	feedback [][]messageButton // the rows below: like and dislike (feedbackRows); nil = none
	isSilent bool              // the phone makes no sound
}

// buttonRows are the rows of buttons below the text; nil = no buttons.
func (message alertMessage) buttonRows() [][]messageButton {
	var rows [][]messageButton
	if len(message.links) > 0 {
		rows = append(rows, message.links)
	}
	return append(rows, message.feedback...)
}

// messageEntity gives a part of the text a format. Offset and Length count
// as Telegram does (utf16Length).
type messageEntity struct {
	Type   string `json:"type"` // always "bold"
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// messageButton is a button below a message: it opens an address, or it is
// a tap that `gogetjob serve` gets (TapReceiver).
type messageButton struct {
	Text    string `json:"text"`
	URL     string `json:"url,omitempty"`
	TapData string `json:"callback_data,omitempty"` // e.g. "like:4812", see tapData
}

// buildMessage lays out one alert (#71). A top fit stands out and rings;
// every other alert is shorter and silent:
//
//	🟢 TOP FIT 8.6                                  6.5  Senior Backend Engineer
//	Senior Software Engineer, GPU Communication    ExampleSoft · Amsterdam, Netherlands
//	ExampleChips · Oslo, Norway · full time        Gap: web services, not GPU or HPC
//	Fits: MPI, C++, Linux clusters                 [ Open posting ] [ Details ]
//	Gap: asks for 5+ years                         [ 👍 Like ] [ 👎 Not for me ]
//	tech 9 · role 9 · level 7 · place 9
//	[ Open posting ] [ Details ]
//	[ 👍 Like ] [ 👎 Not for me ]
//
// An empty field leaves its part out; a line with no parts is left out.
// Each field is put on one line, so a newline in a job's title cannot add a
// line that looks like one of ours. A text field longer than its max…Length
// is cut.
func buildMessage(alert match.Alert) alertMessage {
	title := toShortLine(alert.Title, maxTitleLength)
	company := toShortLine(alert.Company, maxCompanyLength)
	location := joinPlaces(alert)
	hidden := ""
	if alert.Hidden {
		hidden = hiddenTag
	}

	if !alert.IsTopFit {
		return alertMessage{
			text: joinLines(
				fmt.Sprintf("%.1f  %s", alert.Overall, title),
				joinParts(company, location, hidden),
				shortReason(alert),
			),
			links:    addressButtons(alert),
			feedback: feedbackRows(alert.JobID, nil),
			isSilent: true,
		}
	}

	heading := fmt.Sprintf("%s %.1f", topFitMarker, alert.Overall)
	employmentType := toShortLine(toPlainWords(alert.EmploymentType), maxEmploymentTypeLength)
	scores := alert.Scores
	topFit := alertMessage{
		text: joinLines(
			heading,
			title,
			joinParts(company, location, employmentType, hidden),
			fullReason(alert),
			joinParts(
				fmt.Sprintf("tech %d", scores.TechFit),
				fmt.Sprintf("role %d", scores.RoleFit),
				fmt.Sprintf("level %d", scores.SeniorityFit),
				fmt.Sprintf("place %d", scores.LocationFit),
			),
		),
		links:    addressButtons(alert),
		feedback: feedbackRows(alert.JobID, nil),
	}
	if title != "" {
		topFit.entities = []messageEntity{{Type: "bold", Offset: utf16Length(heading + "\n"), Length: utf16Length(title)}}
	}
	return topFit
}

// joinPlaces names the places of the job, the best posting's first. One
// posting: its location as it is. Several postings (#68): at most maxPlaces
// places, and one location text can hold several ("Oslo; Hybrid"). A work
// mode like "Hybrid" counts as a place.
//
//	"Oslo, Norway"
//	"Oslo, Norway; Sampleton; Testville, Sweden"
//	"Oslo, Norway; Sampleton; Testville, Sweden; Exampleby; Mockburg and 2 more"
func joinPlaces(alert match.Alert) string {
	if len(alert.OtherLocations) == 0 {
		return toShortLine(alert.Location, maxLocationLength)
	}
	var places []string
	for _, place := range append(strings.Split(alert.Location, ";"), alert.OtherLocations...) {
		places = append(places, toShortLine(place, maxLocationLength))
	}
	places = dropEmpty(places)
	if len(places) <= maxPlaces {
		return strings.Join(places, "; ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(places[:maxPlaces], "; "), len(places)-maxPlaces)
}

// fullReason is the reason of a top fit: the lines "Fits: …" and "Gap: …",
// or the summary when the score has neither (it was made before #71).
func fullReason(alert match.Alert) string {
	reason := joinLines(
		labelLine("Fits", toShortLine(alert.Fits, maxReasonLength)),
		labelLine("Gap", toShortLine(alert.Gap, maxReasonLength)),
	)
	if reason == "" {
		return toShortLine(alert.Summary, maxSummaryLength)
	}
	return reason
}

// shortReason is the one-line reason of every other alert: what is
// missing. Without a gap it is fullReason: "Fits: …" or the summary.
func shortReason(alert match.Alert) string {
	if gap := toShortLine(alert.Gap, maxReasonLength); gap != "" {
		return labelLine("Gap", gap)
	}
	return fullReason(alert)
}

// addressButtons are the links of an alert: the company's posting, and our
// job page when notify.base_url is set.
func addressButtons(alert match.Alert) []messageButton {
	var buttons []messageButton
	for _, candidate := range []messageButton{
		{Text: "Open posting", URL: toOneLine(alert.PostingURL)},
		{Text: "Details", URL: toOneLine(alert.JobPageURL)},
	} {
		if candidate.URL != "" {
			buttons = append(buttons, candidate)
		}
	}
	return buttons
}

// withAddressesAsText returns the message with a line "Open posting: <URL>"
// per link instead of the link buttons, for when Telegram refuses them. The
// text is cut at maxMessageLength only if the URLs alone are huge.
func (message alertMessage) withAddressesAsText() alertMessage {
	for _, link := range message.links {
		message.text = joinLines(message.text, labelLine(link.Text, link.URL))
	}
	message.text = cutToLength(message.text, maxMessageLength)
	message.links = nil
	return message
}

// DescribeAlert shows the message of one alert as text, for `gogetjob
// notify -job N`: the text Telegram gets, the buttons with their addresses,
// and what the text cannot show:
//
//	[ Open posting ] https://jobs.example.com/4812
//	[ 👍 Like ] [ 👎 Not for me ]
//
//	(rings, the title is bold)
func DescribeAlert(alert match.Alert) string {
	message := buildMessage(alert)
	description := message.text
	for _, link := range message.links {
		description += fmt.Sprintf("\n[ %s ] %s", link.Text, link.URL)
	}
	description += fmt.Sprintf("\n[ %s ] [ %s ]", likeAction.label, dislikeAction.label)
	sound, bold := "rings", "nothing is bold"
	if message.isSilent {
		sound = "silent"
	}
	if len(message.entities) > 0 {
		bold = "the title is bold"
	}
	return fmt.Sprintf("%s\n\n(%s, %s)", description, sound, bold)
}

// labelLine is "label: text", or "" when text is "".
func labelLine(label, text string) string {
	if text == "" {
		return ""
	}
	return label + ": " + text
}

// joinLines puts each text that is not "" on a line of its own.
func joinLines(texts ...string) string {
	return strings.Join(dropEmpty(texts), "\n")
}

// joinParts joins the non-empty parts with partSeparator:
// ("Berlin", "", "hidden job") → "Berlin · hidden job".
func joinParts(parts ...string) string {
	return strings.Join(dropEmpty(parts), partSeparator)
}

// dropEmpty returns the strings that are not "".
func dropEmpty(texts []string) []string {
	var kept []string
	for _, text := range texts {
		if text != "" {
			kept = append(kept, text)
		}
	}
	return kept
}

// toOneLine puts text on one line: every run of spaces, tabs and newlines
// becomes one space, and the ends are trimmed. "Engineer\n Posting: x" →
// "Engineer Posting: x".
func toOneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// toPlainWords writes an ATS's employment type as lowercase words, so
// every board looks the same in the alert:
//
//	"FULL_TIME" → "full time"   (JSON-LD)
//	"FullTime"  → "full time"   (Ashby)
//	"Full-time" → "full time"   (Lever, SmartRecruiters)
//
// "_" and "-" become spaces, and so does the step from a lowercase to an
// uppercase letter.
func toPlainWords(text string) string {
	var words strings.Builder
	previous := ' '
	for _, r := range text {
		switch {
		case r == '_' || r == '-':
			r = ' '
		case unicode.IsUpper(r) && unicode.IsLower(previous):
			words.WriteRune(' ')
		}
		words.WriteRune(unicode.ToLower(r))
		previous = r
	}
	return words.String()
}

// toShortLine puts text on one line (toOneLine) and cuts it at maxLength
// (cutToLength).
func toShortLine(text string, maxLength int) string {
	return cutToLength(toOneLine(text), maxLength)
}

// cutToLength returns text unchanged when it is at most maxLength long
// (utf16Length). Otherwise it cuts it so that the kept part plus cutMark
// fits, and adds cutMark. It never splits a code point: 🚀 is kept or
// dropped whole (an emoji made of several code points may lose its tail).
func cutToLength(text string, maxLength int) string {
	if utf16Length(text) <= maxLength {
		return text
	}
	room := maxLength - utf16Length(cutMark)
	used := 0
	for i, r := range text {
		width := utf16.RuneLen(r)
		if used+width > room {
			return text[:i] + cutMark
		}
		used += width
	}
	return text // not reached: the text was longer than room
}

// utf16Length is the length of text the way Telegram counts it.
func utf16Length(text string) int {
	length := 0
	for _, r := range text {
		length += utf16.RuneLen(r)
	}
	return length
}
