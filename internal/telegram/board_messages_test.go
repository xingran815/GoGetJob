package telegram

// Rules of the messages about job boards (issue #102), checked here against a
// fake Telegram (httptest):
//
//   - The report names each added board: name (or slug), ATS, passes of jobs. A
//     line per reason says how many boards wait.
//   - The question names the board and its examples. When the vet stopped at the
//     JD limit, it says how many job descriptions were read instead. Of a
//     JSON-LD board, which can be any website, it also names the site.
//   - Both are silent and plain text: what a board writes stays on its line, is
//     never markup, and is cut. Neither is ever too long for Telegram.
//   - A failure is an error like that of an alert (sortAnswer), without the
//     token and the chat ID.
//
// When which message is sent: internal/discover/messages_test.go. All boards
// are made up.

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"gogetjob/internal/discover"
	"gogetjob/internal/match"
	"gogetjob/internal/store"
)

// askedCandidate is a board with 2 passes.
func askedCandidate() store.Candidate {
	return store.Candidate{
		ID: 17, ATS: "lever", Slug: "examplesoft", Name: "ExampleSoft", Status: store.CandidateAsk, Passes: 2, JobsSeen: 85,
		Examples: []store.VetExample{
			{Title: "Platform Engineer, Zorb Cluster", Location: "Oslo"},
			{Title: "Site Reliability Engineer", Location: "Remote"},
		},
	}
}

func TestBuildAddedReport(t *testing.T) {
	chips := store.Candidate{Name: "ExampleChips", ATS: "workday", Passes: 12, JobsSeen: 640}
	cloud := store.Candidate{Slug: "examplecloud", ATS: "greenhouse", Passes: 7, JobsSeen: 120} // no name
	labs := store.Candidate{Name: "ExampleLabs", ATS: "ashby", Passes: 5, JobsSeen: 31}
	for _, test := range []struct {
		name   string
		report discover.AddedReport
		want   string
	}{
		{"three boards, others wait for two reasons",
			discover.AddedReport{Added: []store.Candidate{chips, cloud, labs},
				WaitReasons: []discover.WaitReason{{Boards: 2, Reason: "lever answered 429 in this run"}, {Boards: 4, Reason: "15 added today"}}},
			"Discovery: 3 boards added\n" +
				"ExampleChips · workday · 12 of 640 jobs pass\n" +
				"examplecloud · greenhouse · 7 of 120\n" +
				"ExampleLabs · ashby · 5 of 31\n" +
				"2 more wait: lever answered 429 in this run\n" +
				"4 more wait: 15 added today"},
		{"one board, none waits", discover.AddedReport{Added: []store.Candidate{labs}},
			"Discovery: 1 board added\nExampleLabs · ashby · 5 of 31 jobs pass"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := buildAddedReport(test.report)
			if want := (boardMessage{text: test.want}); !reflect.DeepEqual(got, want) {
				t.Errorf("message:\n%+v\nwant:\n%+v", got, want)
			}
		})
	}
}

func TestBuildQuestion(t *testing.T) {
	const examples = "\n· Platform Engineer, Zorb Cluster — Oslo\n· Site Reliability Engineer — Remote"
	add, skip := messageButton{Text: "Add", TapData: "add_board:17"}, messageButton{Text: "Skip", TapData: "skip_board:17"}
	for _, test := range []struct {
		name   string
		change func(candidate *store.Candidate)
		want   boardMessage
	}{
		{"with examples", func(*store.Candidate) {},
			boardMessage{"New board? ExampleSoft · lever · 2 of 85 jobs pass" + examples, []messageButton{add, skip}}},
		{"the vet stopped at the JD limit", func(c *store.Candidate) {
			c.ATS, c.JobsSeen, c.JDsRead, c.IsStoppedAtJDLimit = "workday", 640, 200, true
		}, boardMessage{"New board? ExampleSoft · workday · 2 pass, 200 of 640 JDs read" + examples, []messageButton{add, skip}}},
		{"JDs were read, but all that were needed", func(c *store.Candidate) { c.JDsRead = 60 },
			boardMessage{"New board? ExampleSoft · lever · 2 of 85 jobs pass" + examples, []messageButton{add, skip}}},
		{"no name, an example without a place", func(c *store.Candidate) {
			c.Name, c.Examples = "", []store.VetExample{{Title: "Platform Engineer"}}
		}, boardMessage{"New board? examplesoft · lever · 2 of 85 jobs pass\n· Platform Engineer", []messageButton{add, skip}}},
		{"a JSON-LD board", func(c *store.Candidate) { c.ATS, c.Slug = "jsonld", "https://jobs.example.com/sitemap.xml" },
			boardMessage{"New board? ExampleSoft · jsonld · 2 of 85 jobs pass\nSite: jobs.example.com" + examples, []messageButton{add, skip}}},
		{"after Add", func(c *store.Candidate) { c.Status = store.CandidateApproved },
			boardMessage{"New board? ExampleSoft · lever · 2 of 85 jobs pass" + examples + "\nAdded to the queue",
				[]messageButton{{Text: "Skip instead", TapData: "skip_board:17"}}}},
		{"after Skip", func(c *store.Candidate) { c.Status = store.CandidateSkipped },
			boardMessage{"New board? ExampleSoft · lever · 2 of 85 jobs pass" + examples + "\nSkipped",
				[]messageButton{{Text: "Add instead", TapData: "add_board:17"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := askedCandidate()
			test.change(&candidate)
			if got := buildQuestion(candidate); !reflect.DeepEqual(got, test.want) {
				t.Errorf("message:\n%+v\nwant:\n%+v", got, test.want)
			}
		})
	}
}

// A board writes its titles and places, and an imported list the names.
func TestBoardMessages_HostileTextStaysOnItsLineAndIsCut(t *testing.T) {
	hostile := "<b>x</b> [y](https://example.com)\nAdded to the queue" + strings.Repeat(" 🚀", 1000)
	candidate := askedCandidate()
	candidate.Name = hostile
	for i := range candidate.Examples {
		candidate.Examples[i] = store.VetExample{Title: hostile, Location: hostile}
	}
	candidate.Examples = append(candidate.Examples, candidate.Examples[0])
	report := discover.AddedReport{WaitReasons: []discover.WaitReason{{Boards: 4, Reason: "15 added today"}}}
	for range 100 {
		report.Added = append(report.Added, candidate)
	}

	for name, test := range map[string]struct {
		text      string
		wantLines int
	}{
		"question": {buildQuestion(candidate).text, 1 + 3},
		"report":   {buildAddedReport(report).text, 1 + 20 + 1 + 1},
	} {
		if lines := strings.Count(test.text, "\n") + 1; lines != test.wantLines {
			t.Errorf("%s: %d lines, want %d:\n%s", name, lines, test.wantLines, test.text)
		}
		if length := utf16Length(test.text); length > maxMessageLength-500 {
			t.Errorf("%s: %d long, want far below %d", name, length, maxMessageLength)
		}
		if !strings.Contains(test.text, "<b>x</b> [y](https://example.com) Added to the queue") {
			t.Errorf("%s: the text of the board is changed:\n%s", name, test.text)
		}
	}
	if text := buildAddedReport(report).text; !strings.HasSuffix(text, "\nand 80 more\n4 more wait: 15 added today") {
		t.Errorf("the report does not end with the boards left out and those that wait:\n%s", text)
	}
}

// The whole body: no parse_mode, so Telegram reads no markup.
func TestSendBoardMessages_BodyIsSilentPlainText(t *testing.T) {
	sender, fake := newFakeTelegram(t, answerWith(http.StatusOK, okAnswer))
	if err := sender.SendQuestion(t.Context(), askedCandidate()); err != nil {
		t.Fatal(err)
	}
	report := discover.AddedReport{Added: []store.Candidate{askedCandidate()}}
	if err := sender.SendAddedReport(t.Context(), report); err != nil {
		t.Fatal(err)
	}

	wantBody := func(text string) map[string]any {
		return map[string]any{"chat_id": testChatID, "text": text, "disable_notification": true,
			"link_preview_options": map[string]any{"is_disabled": true}}
	}
	question := wantBody(buildQuestion(askedCandidate()).text)
	question["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{
		map[string]any{"text": "Add", "callback_data": "add_board:17"},
		map[string]any{"text": "Skip", "callback_data": "skip_board:17"},
	}}}
	sent := fake.sent()
	if len(sent) != 2 {
		t.Fatalf("%d requests, want 2", len(sent))
	}
	for i, want := range []map[string]any{question, wantBody(buildAddedReport(report).text)} {
		if sent[i].path != "/bot"+testToken+"/sendMessage" || !reflect.DeepEqual(sent[i].body, want) {
			t.Errorf("request %d to %s:\n got  %v\n want %v", i+1, sent[i].path, sent[i].body, want)
		}
	}
}

func TestSendBoardMessages_Failures(t *testing.T) {
	refusing := func(status int, description string) *Sender {
		sender, _ := newFakeTelegram(t, answerError(status, description))
		return sender
	}
	for _, test := range []struct {
		name         string
		sender       *Sender
		wantSystemic bool // the run then sends no further message
		wantInError  string
	}{
		{"text refused", refusing(http.StatusBadRequest, "Bad Request: message is too long"), false, "message is too long"},
		{"too many requests", refusing(http.StatusTooManyRequests, "Too Many Requests"), true, "429"},
		{"no connection", newNoConnectionSender(), true, "send: "},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, err := range []error{
				test.sender.SendQuestion(t.Context(), askedCandidate()),
				test.sender.SendAddedReport(t.Context(), discover.AddedReport{Added: []store.Candidate{askedCandidate()}}),
			} {
				if err == nil || !strings.Contains(err.Error(), test.wantInError) || errors.Is(err, match.ErrNotifySystemic) != test.wantSystemic {
					t.Errorf("err = %v, want %q in it and systemic = %v", err, test.wantInError, test.wantSystemic)
				}
				if err != nil && (strings.Contains(err.Error(), "TEST-token") || strings.Contains(err.Error(), testChatID)) {
					t.Errorf("the token or the chat ID is in the error: %v", err)
				}
			}
		})
	}
}
