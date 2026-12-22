package match

// The real relevance checker (issue #69): what it sends about a job, and
// how its answer becomes a verdict. The model only answers short questions
// about the job; Go code decides (decideRelevance). The step of the scoring
// stage that uses it is in relevance_stage.go; the rules and their tests
// are in relevance_test.go.

import (
	"context"
	_ "embed" // for //go:embed below
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"go.yaml.in/yaml/v3"
)

// The request of one check. The model can be set in config.yaml
// (score.relevance.model).
const (
	defaultRelevanceModel = anthropic.ModelClaudeHaiku5_5
	relevanceEffort       = anthropic.OutputConfigEffortLow
	relevanceMaxTokens    = 2000 // the answer has about 60 tokens; the rest is room for thinking
)

// relevancePrompt holds the public instructions of the check: how to answer,
// and the two questions about the place. The private profile adds the
// questions about the work (profileQuestions) at start.
//
//go:embed relevance_v2.md
var relevancePrompt string

// relevancePromptPrefix starts every prompt_version of a check. "v2" is the
// version of relevance_v2.md and checkSchema. Raise it by hand when you
// edit one of them.
const relevancePromptPrefix = "relevance-v2-"

// relevanceVerdict is the check's decision about one job.
type relevanceVerdict string

const (
	relevanceNo    relevanceVerdict = "no"    // clearly not worth a scoring call: the job is dropped
	relevanceMaybe relevanceVerdict = "maybe" // unsure: the job is scored
	relevanceYes   relevanceVerdict = "yes"   // a likely match: the job is scored first
)

// noRelevanceReason is the reason next to a "maybe" or a "yes".
const noRelevanceReason = "none"

// The reasons of a "no" (applications.reason "check: …"), one per drop rule
// of decideRelevance.
const (
	reasonInternship      = "internship"
	reasonPlace           = "place"
	reasonNotHandsOn      = "not hands-on"
	reasonOtherProfession = "another profession"
	reasonOtherIT         = "other IT work"
)

// relevanceAnswer is the check's decision about one job.
type relevanceAnswer struct {
	Verdict relevanceVerdict
	Reason  string // for a "no" one of the reason… constants, else noRelevanceReason
}

// checkReply is the model's reply to one yes/no question.
type checkReply string

const (
	replyYes     checkReply = "yes"
	replyNo      checkReply = "no"
	replyUnclear checkReply = "unclear" // the posting does not say enough; never drops a job
)

// checkReplyValues are the replies a yes/no question allows.
var checkReplyValues = []checkReply{replyYes, replyNo, replyUnclear}

// checkReplies is the model's answer, in checkSchema: one reply per
// question. The private profile asks the questions about the work; the
// two about the place are in relevance_v2.md.
type checkReplies struct {
	HandsOn         checkReply `json:"hands_on"`         // hands-on technical work, also with customers
	WantedArea      checkReply `json:"wanted_area"`      // touches a wanted area; a loose match is a "yes"
	OtherProfession checkReply `json:"other_profession"` // the main work is in a profession not wanted
	OtherIT         checkReply `json:"other_it"`         // the main work is IT work not wanted
	Internship      checkReply `json:"internship"`       // an internship, a thesis, a trainee programme, …
	Countries       []string   `json:"countries"`        // where the job can be done, ISO 3166 codes: ["DE", "GB"]
	Remote          checkReply `json:"remote"`           // the job can be done fully remote
}

// profileQuestions are the questions the private profile must ask, each on
// a line with its name: "- hands_on: Is the main work …?"
var profileQuestions = []string{"hands_on", "wanted_area", "other_profession", "other_it", "internship"}

// checkProperties are the fields of checkSchema, in the order the model
// writes them (a map would sort them).
type checkProperties struct {
	HandsOn         any `json:"hands_on"`
	WantedArea      any `json:"wanted_area"`
	OtherProfession any `json:"other_profession"`
	OtherIT         any `json:"other_it"`
	Internship      any `json:"internship"`
	Countries       any `json:"countries"`
	Remote          any `json:"remote"`
}

// replySchema is the schema of one yes/no reply.
var replySchema = map[string]any{"type": "string", "enum": checkReplyValues}

// checkSchema is the answer the API must send (checkReplies).
var checkSchema = map[string]any{
	"type": "object",
	"properties": checkProperties{
		HandsOn:         replySchema,
		WantedArea:      replySchema,
		OtherProfession: replySchema,
		OtherIT:         replySchema,
		Internship:      replySchema,
		Countries:       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		Remote:          replySchema,
	},
	"required":             append(slices.Clone(profileQuestions), "countries", "remote"),
	"additionalProperties": false,
}

// RelevancePlaces are the country lists of the place rule (fit), from the
// front matter of the private profile, as ISO 3166 codes. A country in
// neither list is fine only for a fully remote job. The zero value has no
// place rule: no job is dropped for its place.
type RelevancePlaces struct {
	Fine        []string `yaml:"places_fine"`         // fine on site and remote, e.g. ["XA", "XB"]
	RemoteNever []string `yaml:"places_remote_never"` // never fine on site; remote only unclear, so "maybe"
}

// placeFit is how well the places of a job fit, best first.
type placeFit int

const (
	placeFine     placeFit = iota // a fine place, or no known place
	placeUnclear                  // maybe fine: never drops a job, never a "yes"
	placeRuledOut                 // every place is ruled out: the job is dropped
)

// countryCodeAliases are codes the model may write for a country whose ISO
// 3166 code is another one.
var countryCodeAliases = map[string]string{"UK": "GB", "EL": "GR"}

// countryCode is an ISO 3166 code: two capital letters.
var countryCode = regexp.MustCompile(`^[A-Z]{2}$`)

// fit says how well the countries of a job fit. One fine country is
// enough: the best country wins.
//
//	no place rule, no country, or a reply that is no code → fine: the place is unknown
//	a country in Fine                                    → fine
//	a country in RemoteNever: remote "no"                → ruled out, else unclear
//	any other country: remote "yes"                      → fine
//	                   remote "unclear"                  → unclear
//	                   remote "no"                       → ruled out
func (places RelevancePlaces) fit(countries []string, remote checkReply) placeFit {
	if len(places.Fine) == 0 || len(countries) == 0 {
		return placeFine
	}
	best := placeRuledOut
	for _, country := range countries {
		code := normalizeCountryCode(country)
		if !countryCode.MatchString(code) {
			return placeFine
		}
		best = min(best, places.fitCountry(code, remote))
	}
	return best
}

// fitCountry is fit for one country code.
func (places RelevancePlaces) fitCountry(code string, remote checkReply) placeFit {
	switch {
	case slices.Contains(places.Fine, code):
		return placeFine
	case remote == replyNo:
		return placeRuledOut
	case slices.Contains(places.RemoteNever, code), remote == replyUnclear:
		return placeUnclear
	default: // remote "yes"
		return placeFine
	}
}

// normalizeCountryCode writes a country code the way the lists do: " uk" →
// "GB".
func normalizeCountryCode(country string) string {
	code := strings.ToUpper(strings.TrimSpace(country))
	if alias, ok := countryCodeAliases[code]; ok {
		return alias
	}
	return code
}

// decideRelevance turns the model's replies into the check's verdict. The
// first line that fits wins; "unclear" never drops a job:
//
//	internship "yes"                                   → no, "internship"
//	every country ruled out (RelevancePlaces.fit)      → no, "place"
//	hands_on "no"                                      → no, "not hands-on"
//	other_profession "yes" and wanted_area "no"        → no, "another profession"
//	other_it "yes" and wanted_area "no"                → no, "other IT work"
//	hands_on and wanted_area "yes", other_profession
//	and other_it "no", a fine place                    → yes
//	anything else                                      → maybe
func decideRelevance(replies checkReplies, places RelevancePlaces) relevanceAnswer {
	place := places.fit(replies.Countries, replies.Remote)
	switch {
	case replies.Internship == replyYes:
		return dropBecause(reasonInternship)
	case place == placeRuledOut:
		return dropBecause(reasonPlace)
	case replies.HandsOn == replyNo:
		return dropBecause(reasonNotHandsOn)
	case replies.OtherProfession == replyYes && replies.WantedArea == replyNo:
		return dropBecause(reasonOtherProfession)
	case replies.OtherIT == replyYes && replies.WantedArea == replyNo:
		return dropBecause(reasonOtherIT)
	case replies.HandsOn == replyYes && replies.WantedArea == replyYes &&
		replies.OtherProfession == replyNo && replies.OtherIT == replyNo && place == placeFine:
		return relevanceAnswer{Verdict: relevanceYes, Reason: noRelevanceReason}
	default:
		return relevanceAnswer{Verdict: relevanceMaybe, Reason: noRelevanceReason}
	}
}

// dropBecause is the answer "no" with its reason.
func dropBecause(reason string) relevanceAnswer {
	return relevanceAnswer{Verdict: relevanceNo, Reason: reason}
}

// anthropicChecker is the real RelevanceChecker: one Claude API call per job.
type anthropicChecker struct {
	client *anthropicClient
}

// NewAnthropicRelevanceChecker is the real checker for poll. It reads the
// private profile of the check at profilePath (parseRelevanceProfile; an
// error when it is missing, empty or broken) and asks model about each job;
// "" means defaultRelevanceModel. It also returns the country lists of the
// profile: the stage needs them to decide (RelevanceConfig.Places). The SDK
// reads the key from ANTHROPIC_API_KEY.
func NewAnthropicRelevanceChecker(model, profilePath string) (RelevanceChecker, RelevancePlaces, error) {
	text, err := readTextFile(profilePath)
	if err != nil {
		return nil, RelevancePlaces{}, fmt.Errorf("read relevance profile: %w", err)
	}
	if text == "" {
		return nil, RelevancePlaces{}, fmt.Errorf("relevance profile %s is empty: write into it the country lists and the questions about the work", profilePath)
	}
	profile, err := parseRelevanceProfile(text)
	if err != nil {
		return nil, RelevancePlaces{}, fmt.Errorf("relevance profile %s: %w", profilePath, err)
	}
	if model == "" {
		model = defaultRelevanceModel
	}
	client := anthropic.NewClient()
	checker := anthropicChecker{&anthropicClient{
		client:        &client,
		config:        newAnthropicConfig(relevanceMaxTokens, model, relevanceEffort),
		systemPrompt:  relevancePrompt + "\nThe questions about the work:\n" + profile.questions,
		promptVersion: relevancePromptVersion(text), // the whole file: the country lists change verdicts too
		schema:        checkSchema,
	}}
	return checker, profile.places, nil
}

// relevanceProfile is the private profile of the check, split in two.
type relevanceProfile struct {
	places    RelevancePlaces // the front matter: only the code reads it
	questions string          // the rest: the questions about the work, sent to the model
}

// parseRelevanceProfile splits the private profile into the front matter,
// YAML between two "---" lines, and the questions about the work:
//
//	---
//	places_fine: [XA, XB]
//	places_remote_never: [XC]
//	---
//	- hands_on: Is the main work …?
//	- wanted_area: Does the job touch …?
//
// It is an error when the front matter or places_fine is missing, a list
// holds something that is not a country code, or a question of
// profileQuestions is not asked.
func parseRelevanceProfile(text string) (relevanceProfile, error) {
	rest, hasStart := strings.CutPrefix(text, "---\n")
	frontMatter, questions, hasEnd := strings.Cut(rest, "\n---\n")
	if !hasStart || !hasEnd {
		return relevanceProfile{}, errors.New(`no front matter: start the file with the country lists between two "---" lines`)
	}

	var places RelevancePlaces
	decoder := yaml.NewDecoder(strings.NewReader(frontMatter))
	decoder.KnownFields(true) // a typo in a key is an error, not an empty list
	if err := decoder.Decode(&places); err != nil {
		return relevanceProfile{}, fmt.Errorf("read the front matter: %w", err)
	}
	for _, list := range []*[]string{&places.Fine, &places.RemoteNever} {
		for i, country := range *list {
			(*list)[i] = normalizeCountryCode(country)
			if !countryCode.MatchString((*list)[i]) {
				return relevanceProfile{}, fmt.Errorf("front matter: %q is not a two-letter ISO 3166 country code", country)
			}
		}
	}
	if len(places.Fine) == 0 {
		return relevanceProfile{}, errors.New("front matter: places_fine is empty: list the countries where a job on site is fine")
	}

	questions = strings.TrimSpace(questions)
	for _, name := range profileQuestions {
		if !strings.Contains(questions, name+":") {
			return relevanceProfile{}, fmt.Errorf("the question %q is missing: write a line %q", name, "- "+name+": …?")
		}
	}
	return relevanceProfile{places: places, questions: questions}, nil
}

// relevancePromptVersion is the prompt_version of a check, e.g.
// "relevance-v2-3fa2c9e1". Editing the profile changes it by itself.
func relevancePromptVersion(profile string) string {
	return relevancePromptPrefix + profileHash(profile)
}

// CheckRelevance sends one job to the model and returns its answer text as
// it came: the stage decides with it (decodeRelevance). Errors and facts
// are those of anthropicClient.Score.
func (c anthropicChecker) CheckRelevance(ctx context.Context, job JobToCheck) (ScoreAnswer, error) {
	return c.client.ask(ctx, formatCheckMessage(job))
}

// decodeRelevance reads the model's answer text and decides with
// decideRelevance. An answer that does not parse, or a reply other than
// "yes", "no" or "unclear", is an error: a broken answer must never drop a
// job.
func decodeRelevance(text string, places RelevancePlaces) (relevanceAnswer, error) {
	var replies checkReplies
	if err := json.Unmarshal([]byte(text), &replies); err != nil {
		return relevanceAnswer{}, fmt.Errorf("decode the answer: %w", err)
	}
	if err := replies.validate(); err != nil {
		return relevanceAnswer{}, err
	}
	return decideRelevance(replies, places), nil
}

// validate returns an error when a reply is not one of checkReplyValues: a
// missing one reads "".
func (replies checkReplies) validate() error {
	named := []struct {
		name  string
		reply checkReply
	}{
		{"hands_on", replies.HandsOn},
		{"wanted_area", replies.WantedArea},
		{"other_profession", replies.OtherProfession},
		{"other_it", replies.OtherIT},
		{"internship", replies.Internship},
		{"remote", replies.Remote},
	}
	for _, field := range named {
		if !slices.Contains(checkReplyValues, field.reply) {
			return fmt.Errorf("broken answer: %s is %q, want one of %q", field.name, field.reply, checkReplyValues)
		}
	}
	return nil
}

// formatCheckMessage writes the user message of a check. A missing field
// reads "unknown":
//
//	Title: GPU Inference Engineer
//	Company: Examplo Compute
//	Location: Remote (Freedonia)
//	Employment type: Full-time
//	Departments: Inference, Platform
//
//	From the job text:
//	Your role: write and tune CUDA kernels …
//	[…]
//	Requirements: 3 years of C++ …
func formatCheckMessage(job JobToCheck) string {
	lines := []string{
		"Title: " + job.Title,
		"Company: " + job.Company,
		"Location: " + orUnknown(job.Location),
		"Employment type: " + orUnknown(job.EmploymentType),
		"Departments: " + orUnknown(strings.Join(job.Departments, ", ")),
		"",
		"From the job text:",
		strings.Join(cutCheckText(job.Text), "\n[…]\n"),
	}
	return strings.Join(lines, "\n")
}

// How many characters of the job text the parts of cutCheckText have.
const (
	checkTextPartLength   = 380 // the tasks, and the requirements
	remoteTextPartLength  = 160 // the words around "remote"
	remoteTextBeforeMatch = 60  // of these, so many before "remote"
)

// What cutCheckText looks for in a job text, in the languages of the boards.
var (
	// Where the text starts to describe the work. The weak ones also stand in
	// introductions ("the role of AI"): used only when there is no clear one.
	clearTasksHeading = regexp.MustCompile(`(?i)(responsibilities|what you.ll do|your role|job description|your tasks` +
		`|deine aufgaben|ihre aufgaben|das erwartet dich|aufgaben|vos missions|responsabilidades|your contribution|岗位职责)`)
	weakTasksHeading = regexp.MustCompile(`(?i)(in this role|the role|you will|\bmissions)`)
	// Where the text starts to say what the job asks for.
	requirementsHeading = regexp.MustCompile(`(?i)(requirements|qualifications|your profile|what you.ll need|what we.re looking for` +
		`|about you|who you are|you have|dein profil|ihr profil|das bringst du|das zeichnet|was dich|qualifikation|must have|minimum` +
		`|profil recherch|votre profil|requisitos|perfil|任职|skills)`)
	// Some countries are fine only for a remote job.
	remoteWork = regexp.MustCompile(`(?i)(remot|home ?office|work from (home|anywhere))`)
)

// cutCheckText takes the parts of a job text that say what the job is.
// Most texts start with a page about the company, which does not.
//
//  1. from the tasks heading on; no heading: from the start
//  2. from the requirements heading on, if there is one
//  3. the words around the first "remote", if parts 1 and 2 do not have it
func cutCheckText(text string) []string {
	text = collapseSpaces(text)
	tasks := text
	for _, heading := range []*regexp.Regexp{clearTasksHeading, weakTasksHeading} {
		if found := heading.FindStringIndex(text); found != nil {
			tasks = text[found[0]:]
			break
		}
	}
	parts := []string{firstCharacters(tasks, checkTextPartLength)}

	// Behind the first part, so that both parts do not show the same text;
	// else anywhere.
	behindFirstPart := strings.TrimPrefix(tasks, parts[0])
	for _, rest := range []string{behindFirstPart, text} {
		if found := requirementsHeading.FindStringIndex(rest); found != nil {
			parts = append(parts, firstCharacters(rest[found[0]:], checkTextPartLength))
			break
		}
	}

	if found := remoteWork.FindStringIndex(text); found != nil && !slices.ContainsFunc(parts, remoteWork.MatchString) {
		before := []rune(text[:found[0]])
		start := len(string(before[:max(0, len(before)-remoteTextBeforeMatch)])) // in bytes
		parts = append(parts, firstCharacters(text[start:], remoteTextPartLength))
	}
	return parts
}

// firstCharacters returns the first count characters of text (not bytes:
// "ü" is one character).
func firstCharacters(text string, count int) string {
	characters := []rune(text)
	return string(characters[:min(count, len(characters))])
}
