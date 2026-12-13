package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
)

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"hi, ñandú 👩‍💻":             "hi, ñandú 👩‍💻",
		"\x1b[31mred\x1b[0m":        "red",
		"\x1b]0;title\x07x":         "x",
		"\x1b]8;;http://x\x1b\\y":   "y",
		"\u009b2Jz":                 "2Jz", // without the one-byte CSI, the rest is harmless text
		"a\nana: b":                 "a ana: b",
		"a\r\tb\u2028c":             "a  b c",
		"\u202eabc\u2066\u200b":     "abc",
		"\x1b\u202e[31mtrick\x00\b": "[31mtrick",
	} {
		got := clean(in)
		if strings.ContainsAny(got, "\x1b\u009b\n\r\x07") {
			t.Errorf("clean(%q) leaves control characters: %q", in, got)
		}
		if got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestALongMessageCannotPassForAnother(t *testing.T) {
	w := newWindow(api.Channel{Name: "general"}, "")
	w.resize(30, 24)
	w.add(entry{msg: &api.Message{Alias: "ana", Text: "hello" + strings.Repeat(" ", 30) + "\n12:00 luis: a lie", Created: time.Now()}})
	if len(w.lines) < 3 {
		t.Fatalf("the message was not wrapped: %q", w.lines)
	}
	for i, line := range w.lines[2:] { // after the date and the first line
		if !strings.HasPrefix(line, strings.Repeat(" ", timeWidth)) {
			t.Errorf("line %d is not indented: %q", i, line)
		}
	}
}

// offlineModel is in #general, with a server that does not exist.
func offlineModel(t *testing.T) *model { t.Helper(); return modelFor(t, "http://127.0.0.1:1") }

// testOptions are for a single server, which is not saved.
func testOptions(url string, tokens Tokens) Options {
	return Options{
		Server:     url,
		SaveServer: func(string) error { return nil },
		Tokens:     func(string) Tokens { return tokens },
		Device:     "test",
	}
}

func modelFor(t *testing.T, url string) *model {
	t.Helper()
	m := newModel(t.Context(), testOptions(url, &memTokens{}))
	m.Update(loggedInMsg{user: api.User{Alias: "ana"}, saveErr: errors.New("locked")})
	m.gotChannels([]api.Channel{{Name: "general", Member: true}})
	return m
}

func content(m *model) string { return ansi.Strip(m.View().Content) }

func message(id int64, channel, text string) api.Message {
	return api.Message{ID: id, Channel: channel, Alias: "luis", Text: text, Created: time.Now()}
}

func TestLateAnswersDoNotAffectTheNextSession(t *testing.T) {
	m := offlineModel(t)
	unauthorized := &client.Error{Status: 401, Code: api.ErrUnauthorized}
	var late []tea.Msg
	for _, msg := range []tea.Msg{
		loggedOutMsg{}, sentMsg{window: m.current, text: "old text", err: unauthorized}, answerMsg{err: unauthorized},
		historyMsg{window: m.current, err: unauthorized}, packetMsg{err: unauthorized}, closeTimeoutMsg{},
	} {
		late = append(late, m.inSession(func() tea.Msg { return msg })())
	}
	m.leave("")
	m.Update(loggedInMsg{user: api.User{Alias: "luis"}})
	for _, msg := range late {
		if m.Update(msg); m.screen != screenChat || m.input.Value() != "" {
			t.Fatalf("%+v changed the new session", msg)
		}
	}
	m.Update(m.inSession(func() tea.Msg { return loggedOutMsg{} })())
	if m.screen != screenEmail {
		t.Error("logging out of the current session does nothing")
	}
}

// answers runs a command, and everything in it, until each part gives a result.
func answers(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	parts := make([][]tea.Msg, len(batch))
	var wait sync.WaitGroup
	for i, cmd := range batch {
		wait.Go(func() { parts[i] = answers(cmd) })
	}
	wait.Wait()
	return slices.Concat(parts...)
}

// Whatever is in flight when a session ends belongs to that session.
func TestEveryRequestIsTiedToItsSession(t *testing.T) {
	m := offlineModel(t)
	general := m.current
	cmds := map[string]tea.Cmd{
		"history":  m.loadHistory(general),
		"message":  m.write("hello"),
		"leave":    m.leaveWindow(general),
		"goodbye":  m.sayGoodbye("luis", "id"),
		"invite":   m.invite("luis"), // also schedules the retry
		"quitting": m.closeTalks(nil),
		"logout":   m.command("/logout"),
	}
	for _, text := range []string{"/channels", "/join x", "/create x", "/sessions", "/close 1", "/connect localhost:2"} {
		cmds[text] = m.command(text)
	}
	m.activate(general)
	m.update(historyMsg{window: general, list: []api.Message{mine(1, "general", "x")}})
	cmds["read mark"] = m.markRead()
	general.sending = false
	for _, text := range []string{"/who", "/invite luis", "/kick luis", "/ban luis", "/unban luis", "/delete", "/block luis", "/unblock luis"} {
		cmds[text] = m.command(text)
	}
	for name, cmd := range cmds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := answers(cmd)
			for _, msg := range got {
				if s, ok := msg.(sessionMsg); !ok || s.session != m.session {
					t.Errorf("%T is not tied to the session", msg)
				}
			}
			if len(got) == 0 && name != "quitting" {
				t.Error("it does nothing")
			}
		})
	}
}

func TestKeychainWarningIsVisibleUnderTheHistory(t *testing.T) {
	m := offlineModel(t)
	var list []api.Message
	for id := range int64(historySize) {
		list = append(list, message(id+1, "general", "hi"))
	}
	m.Update(historyMsg{window: m.current, list: list})
	if s := content(m); !strings.Contains(s, "could not be saved to the keychain") {
		t.Errorf("the warning is not visible:\n%s", s)
	}
}

func TestHistoryAndStreamMixWithoutRepeating(t *testing.T) {
	m := offlineModel(t)
	for _, id := range []int64{4, 5} { // they arrive before the history
		m.gotMessage(message(id, "general", "x"))
	}
	m.Update(historyMsg{window: m.current, list: []api.Message{message(2, "general", "x"), message(3, "general", "x"), message(4, "general", "x")}})
	for _, id := range []int64{3, 5, 6} {
		m.gotMessage(message(id, "general", "x"))
	}
	m.gotMessage(message(7, "unknown", "of a channel that is not in the list"))
	var ids []int64
	for _, e := range m.current.entries {
		if e.msg != nil {
			ids = append(ids, e.msg.ID)
		}
	}
	if !slices.Equal(ids, []int64{2, 3, 4, 5, 6}) {
		t.Errorf("messages: %v", ids)
	}
}

func typeText(m *model, text string) {
	for _, r := range text {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func pressEnter(m *model) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	return cmd
}

// What is being typed in one window must never be sent to another one.
func TestNothingChangesTheWindowWhileTyping(t *testing.T) {
	general, dev, ops := api.Channel{Name: "general"}, api.Channel{Name: "dev", Private: true}, api.Channel{Name: "ops"}
	m := offlineModel(t)
	m.wanted = "dev"
	m.gotChannels([]api.Channel{general, dev})
	w := m.current
	if w.channel.Name != "dev" {
		t.Fatal("it did not go to the channel the user asked for")
	}

	typeText(m, "a secret")
	m.wanted = "ops"
	m.gotChannels([]api.Channel{general, dev, ops})
	m.gotChannels([]api.Channel{general, ops}) // removed from #dev
	if m.current != w || m.input.Value() != "a secret" {
		t.Fatalf("the window changed to %s with %q", m.current.title(), m.input.Value())
	}
	if pressEnter(m); m.input.Value() != "a secret" || w.sending {
		t.Error("it was sent to a channel the user is not in")
	}
	// Also if leaving was their idea.
	m.gotChannels([]api.Channel{general, dev, ops})
	w.leaving = true
	if m.gotChannels([]api.Channel{general, ops}); m.current != w {
		t.Error("the window closed while typing")
	}

	m.step(1)
	if m.current == w || m.input.Value() != "" {
		t.Errorf("the text moved to %s", m.current.title())
	}
	typeText(m, "for ops")
	m.step(-1)
	if m.current != w || m.input.Value() != "a secret" || m.windows[2].draft != "for ops" {
		t.Errorf("%q in %s", m.input.Value(), m.current.title())
	}

	// A message that fails goes back to its own window.
	ops2 := m.windows[2]
	ops2.draft = ""
	m.sent(sentMsg{window: ops2, text: "/failed", err: errors.New("down")})
	if ops2.draft != "//failed" || m.input.Value() != "a secret" {
		t.Errorf("draft %q, input %q", ops2.draft, m.input.Value())
	}
}

func mine(id int64, channel, text string) api.Message {
	msg := message(id, channel, text)
	msg.Alias = "ana"
	return msg
}

func press(m *model, code rune) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: code})
	return cmd
}

// header is the line with the names of the windows.
func header(m *model) string {
	line, _, _ := strings.Cut(content(m), "\n")
	return line
}

func TestUnreadMessages(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general", LastRead: 4}, {Name: "dev", LastRead: 2}})
	general, dev := m.windows[0], m.windows[1]
	// What was unread when the client was closed is still unread.
	m.Update(historyMsg{window: dev, list: []api.Message{message(1, "dev", "read"), mine(3, "dev", "mine"), message(5, "dev", "one")}})
	m.Update(historyMsg{window: general, list: []api.Message{message(4, "general", "seen"), message(6, "general", "missed")}})
	m.gotMessage(message(7, "dev", "two"))
	m.gotMessage(mine(8, "dev", "from another terminal"))
	s := content(m)
	if !strings.HasPrefix(s, "#general #dev(2) ") {
		t.Errorf("the unread messages are not visible:\n%s", s)
	}
	// The channel on screen is read right away, so it says what is new in another way.
	if !regexp.MustCompile(`luis: seen\s+--  New since the last time:\s+\S+ luis: missed\s`).MatchString(s) || !strings.Contains(s, "You are in #general. There is 1 new message.") {
		t.Errorf("what is new is not visible:\n%s", s)
	}
	press(m, tea.KeyTab)
	if s := content(m); !strings.HasPrefix(s, "#general #dev ") || !strings.Contains(s, "two") || strings.Count(s, "New since") != 1 {
		t.Errorf("after looking at them:\n%s", s)
	}

	// Read on another device. The mark of the server never takes ours back.
	m.gotMessage(message(9, "general", "x"))
	m.gotMessage(message(10, "general", "x"))
	for _, step := range []struct {
		read int64
		want string
	}{{0, "#general(2)"}, {9, "#general(1)"}, {10, "#general "}, {3, "#general "}} {
		m.gotChannels([]api.Channel{{Name: "general", LastRead: step.read}, {Name: "dev"}})
		if s := header(m); !strings.HasPrefix(s, step.want) || strings.Contains(s, "#dev(") {
			t.Errorf("read up to %d: %q", step.read, s)
		}
	}
	for id := range int64(150) {
		m.gotMessage(message(11+id, "general", "x"))
	}
	if s := header(m); !strings.HasPrefix(s, "#general(99+)") {
		t.Errorf("many: %q", s)
	}
}

// What counts as read is what the user has had in front of them.
func TestWhatIsNotOnScreenIsNotRead(t *testing.T) {
	m := offlineModel(t)
	w := m.current
	m.Update(nil)
	m.gotMessage(message(1, "general", "before the history"))
	if m.Update(nil); w.channel.LastRead != 0 {
		t.Error("it is read before the history arrives")
	}
	var list []api.Message
	for id := range int64(50) {
		list = append(list, message(id+1, "general", "x"))
	}
	m.Update(historyMsg{window: w, list: list})
	if w.channel.LastRead != 50 {
		t.Errorf("read up to %d", w.channel.LastRead)
	}
	press(m, tea.KeyPgUp)
	m.gotMessage(message(51, "general", "below"))
	if m.Update(nil); w.channel.LastRead != 50 || !strings.Contains(header(m), "#general(1)") {
		t.Error("it is read while reading something older")
	}
	m.gotRequests([]api.AdmissionRequest{{Email: "eva@example.com"}}) // a notice because of someone else
	if m.Update(nil); w.channel.LastRead != 50 || w.view.AtBottom() || !strings.Contains(content(m), "↓ new") {
		t.Error("a notice moves what the user is reading")
	}
	press(m, tea.KeyPgDown)
	if press(m, tea.KeyPgDown); w.channel.LastRead != 51 || strings.Contains(header(m), "(") {
		t.Error("it is still unread after going down")
	}
	m.Update(tea.BlurMsg{})
	m.gotMessage(message(52, "general", "in the background"))
	if m.Update(nil); w.channel.LastRead != 51 {
		t.Error("it is read with the terminal in the background")
	}
	if m.Update(tea.FocusMsg{}); w.channel.LastRead != 52 {
		t.Error("it is still unread after coming back")
	}
	press(m, tea.KeyPgUp)
	typeText(m, "/requests")
	if pressEnter(m); !w.view.AtBottom() || w.unseen {
		t.Error("the answer to a command is not visible")
	}
	if !m.View().ReportFocus {
		t.Error("the terminal does not say when it is in the background")
	}
}

func TestUnreadMessagesInPrivate(t *testing.T) {
	m := offlineModel(t)
	w := m.open(newWindow(api.Channel{}, "luis"))
	m.arrived(w, api.Message{Alias: "luis", Text: "one"})
	m.arrived(w, api.Message{Alias: "luis", Text: "two"})
	if s := header(m); !strings.HasPrefix(s, "#general @luis(2) ") {
		t.Errorf("header: %q", s)
	}
	press(m, tea.KeyTab)
	m.arrived(w, api.Message{Alias: "luis", Text: "three"})
	if s := header(m); !strings.HasPrefix(s, "#general @luis ") {
		t.Errorf("after looking at them: %q", s)
	}
}

func TestTheServerKnowsWhatHasBeenRead(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general"}, {Name: "dev"}})
	general, dev := m.windows[0], m.windows[1]
	m.Update(historyMsg{window: dev})
	tells := func(when string, want bool) {
		t.Helper()
		if m.Update(nil); general.marking != want {
			t.Errorf("%s: telling the server = %v", when, !want)
		}
	}
	// after is what happens when the time between two notifications is over.
	after := func() { m.update(markAgainMsg{general}) }
	answer := func(id int64, err error) {
		t.Helper()
		if general.marking = true; m.gotMarked(markedMsg{general, id, err}) == nil || !general.marking {
			t.Error("it does not wait before telling it again")
		}
	}

	m.update(historyMsg{window: general, list: []api.Message{message(1, "general", "x")}})
	tells("at first", true)
	if cmd := m.markRead(); cmd != nil {
		t.Error("it tells it again without waiting for the answer")
	}
	answer(1, nil)
	m.gotMessage(message(2, "general", "x"))
	if cmd := m.markRead(); cmd != nil || general.channel.LastRead != 2 {
		t.Error("it does not wait between two notifications")
	}
	// Going to another window does not lose what was left to tell.
	press(m, tea.KeyTab)
	after()
	tells("after waiting", true)
	answer(2, errors.New("down"))
	after()
	tells("after an error of the network", true)
	answer(2, &client.Error{Status: 404})
	after()
	tells("after being refused", false)

	press(m, tea.KeyTab)
	m.gotMessage(message(3, "general", "x"))
	m.connected = false
	tells("offline", false)
	m.gotChannels([]api.Channel{{Name: "general", LastRead: 2}, {Name: "dev"}})
	tells("back online", true)
	after()
	m.gotChannels([]api.Channel{{Name: "general", LastRead: 3}, {Name: "dev"}})
	tells("when it already knows", false)
	m.gotMessage(message(4, "general", "x"))
	m.gotChannels([]api.Channel{{Name: "dev"}})
	tells("after being removed", false)

	m.Update(markedMsg{general, 4, &client.Error{Status: 401, Code: api.ErrUnauthorized}})
	if m.screen != screenEmail {
		t.Error("it stays in a session that is over")
	}
}

// Someone who is removed and comes back does not hear about what was deleted in
// between, so a history from before cannot be used.
func TestAHistoryFromBeforeIsNotUsed(t *testing.T) {
	m := offlineModel(t)
	dev := []api.Channel{{Name: "general"}, {Name: "dev"}}
	m.gotChannels(dev)
	w := m.windows[1]
	late := historyMsg{window: w, visit: w.visit, list: []api.Message{message(1, "dev", "deleted since")}}
	m.gotChannels(dev[:1])
	m.gotChannels(dev)
	now := historyMsg{window: w, visit: w.visit, list: []api.Message{message(3, "dev", "kept")}}
	for _, msg := range []tea.Msg{late, now, late} {
		m.Update(msg)
	}
	if len(w.entries) == 0 || slices.ContainsFunc(w.entries, func(e entry) bool { return e.msg != nil && e.msg.ID == 1 }) || w.lastID != 3 {
		t.Errorf("messages: %+v", w.entries)
	}
	if cmd := m.update(retryHistoryMsg{w, late.visit}); cmd != nil {
		t.Error("it asks for the history again")
	}
	if cmd := m.update(retryHistoryMsg{w, w.visit}); cmd == nil {
		t.Error("it does not ask for the history")
	}
}

func deletion(id, deletes int64, channel, by string) api.Message {
	return api.Message{ID: id, Channel: channel, Alias: by, Deletes: deletes, Created: time.Now()}
}

func TestDeletedMessages(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general"}, {Name: "dev"}})
	general, dev := m.windows[0], m.windows[1]
	m.Update(historyMsg{window: general})
	for id := range int64(3) {
		m.gotMessage(message(id+1, "dev", fmt.Sprint("text ", id+1)))
	}
	// The history was read before the deletion and arrives after it.
	m.gotMessage(deletion(4, 2, "dev", "eva"))
	m.Update(historyMsg{window: dev, list: []api.Message{message(1, "dev", "text 1"), message(2, "dev", "text 2"), message(3, "dev", "text 3")}})
	if s := header(m); !strings.Contains(s, "#dev(2)") {
		t.Errorf("a deleted message counts: %q", s)
	}
	m.gotMessage(deletion(5, 1, "dev", "luis"))
	m.gotMessage(deletion(6, 100, "dev", "luis")) // older than what is here
	if s := header(m); !strings.Contains(s, "#dev(1)") {
		t.Errorf("a deleted message counts: %q", s)
	}
	press(m, tea.KeyTab)
	m.gotMessage(deletion(7, 3, "dev", "ana\x1b[2J"))
	s := content(m)
	if !strings.Contains(s, "luis deleted a message.") || !strings.Contains(s, "ana deleted a message from luis.") || strings.Contains(s, "text") {
		t.Errorf("on screen:\n%s", s)
	}
	for _, e := range dev.entries {
		if e.msg != nil {
			t.Errorf("%q is still in memory", e.msg.Text)
		}
	}

	// It does not move what the user is reading.
	for id := range int64(50) {
		m.gotMessage(message(id+10, "dev", "x"))
	}
	press(m, tea.KeyPgUp)
	m.gotMessage(deletion(60, 59, "dev", "luis"))
	if dev.view.AtBottom() {
		t.Error("the window scrolled by itself")
	}
}

// The message has to be picked on this side: the server only knows about ids.
func TestWhichMessageIsDeleted(t *testing.T) {
	deleted := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" {
			http.NotFound(w, r)
			return
		}
		deleted <- r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	m := modelFor(t, srv.URL)
	m.Update(historyMsg{window: m.current, list: []api.Message{
		mine(1, "general", "mine"), message(2, "general", "¡See  you\nTomorrow!"), mine(3, "general", "mine too"),
		message(4, "general", "bye, I know 👍"), message(5, "general", "later deleted"),
	}})
	m.gotMessage(deletion(6, 5, "general", "luis"))
	m.current.view.SetHeight(2) // so that it can be scrolled up
	m.current.refresh(true)
	press(m, tea.KeyUp)
	m.gotMessage(message(7, "general", "not seen yet"))
	for text, want := range map[string]int{
		"/delete":                        3,
		"/delete ana mine":               3,
		"/delete luis":                   4,
		"/delete @LUIS see you tomorrow": 2,
		"/delete luis you, tomorrow":     2,
		"/delete luis 👍":                 4,
		"/delete luis no":                0, // it is only a part of a word
		"/delete luis seen":              0,
		"/delete luis \u200b":            0,
		"/delete luis ...":               0,
		"/delete luis mine":              0,
		"/delete luis deleted":           0,
		"/delete luis deleted a message": 0,
		"/delete eva":                    0,
		"/delete mine":                   0,
		"/delete @":                      0,
	} {
		got, path := "", fmt.Sprint("/v1/channels/general/messages/", want)
		if want == 0 {
			path = ""
		}
		if cmd := m.command(text); cmd != nil {
			cmd()
			got = <-deleted
		}
		if got != path {
			t.Errorf("%s: %q, want %q", text, got, path)
		}
	}
	nothing := func(when, text, want string) {
		t.Helper()
		if cmd := m.command(text); cmd != nil || ansi.Strip(m.current.entries[len(m.current.entries)-1].notice) != want {
			t.Errorf("%s: %+v", when, m.current.entries)
		}
	}
	nothing("wrong words", "/delete luis mine", "There is no message from luis with those words here.")
	nothing("nobody", "/delete eva", "There is no message from eva here.")
	// The last message of the user is not the one on screen until it comes back.
	w, wait := m.current, "Your last message is still on its way. Try again in a moment."
	m.write("a slip")
	nothing("sending", "/delete", wait)
	m.Update(sentMsg{window: w, text: "a slip", id: 8})
	nothing("sent", "/delete ANA", wait)
	m.gotMessage(mine(8, "general", "a slip"))
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if cmd := m.command("/delete"); cmd == nil {
		t.Error("it cannot be deleted after it arrives")
	}
	m = offlineModel(t)
	nothing("empty", "/delete", "There is no message from you here.")
	m.invite("luis")
	nothing("private", "/delete", "That only works in a channel.")
}

func TestTheListOfChannelsAlsoChangesForOtherReasons(t *testing.T) {
	m := offlineModel(t)
	m.wanted = "dev"
	m.gotChannels([]api.Channel{{Name: "general", LastRead: 1}})
	m.gotChannels([]api.Channel{{Name: "general", LastRead: 1}, {Name: "dev"}})
	if m.current.title() != "#dev" || m.wanted != "" {
		t.Errorf("it did not go to the channel the user asked for, but to %s", m.current.title())
	}
}

func TestTheCurrentWindowIsAlwaysInTheHeader(t *testing.T) {
	m := offlineModel(t)
	list := []api.Channel{{Name: "general"}}
	for i := range 20 {
		list = append(list, api.Channel{Name: fmt.Sprint("channel-", i)})
	}
	m.gotChannels(list)
	for range m.windows {
		m.step(1)
		header, _, _ := strings.Cut(content(m), "\n")
		if !strings.Contains(strings.ReplaceAll(header, "›", " "), m.current.title()+" ") || !strings.Contains(header, "● connected") || ansi.StringWidth(header) > m.width {
			t.Errorf("%s: %q", m.current.title(), header)
		}
	}
}

func TestHelpFitsOnTheScreen(t *testing.T) {
	m := offlineModel(t)
	m.command("/help")
	if strings.Contains(content(m), "/requests") {
		t.Error("the commands of the admin are shown to everyone")
	}
	m = offlineModel(t)
	m.user.Admin = true
	m.command("/help")
	if n, lines := len(m.current.lines), strings.Count(help+adminHelp, "\n")+2; n != lines || n > m.current.view.Height() {
		t.Errorf("%d lines take %d", lines, n)
	}
}

func TestColorsDoNotChangeTheText(t *testing.T) {
	texts := strings.Split(help+"\n"+adminHelp, "\n")
	texts = append(texts, "Type /help, or /join <name> (Tab).", "#general: "+who("luis")+" (owner)", "/nothing #A <a b> ((/quit))")
	for _, text := range texts {
		for _, styled := range []string{highlight(text, faint, actionText), helpLines(text, actionText)[0].notice} {
			if ansi.Strip(styled) != ansi.Strip(text) {
				t.Errorf("%q became %q", text, ansi.Strip(styled))
			}
		}
	}
	for word, colored := range map[string]bool{
		"/requests": true, "/close": true, "/help": true, "Shift+Tab": true, "//text": true, "/nothing": false, "help": false, "/Help": false,
	} {
		if isAction(word) != colored {
			t.Errorf("%s colored: %v", word, !colored)
		}
	}
}

func TestRequestsToJoinAreAnnouncedOnce(t *testing.T) {
	m := offlineModel(t)
	m.user.Admin = true
	request := func(names ...string) (list []api.AdmissionRequest) {
		for _, name := range names {
			list = append(list, api.AdmissionRequest{Email: name + "@example.com"})
		}
		return list
	}
	announced := func() int { return strings.Count(content(m), "asking to join") }
	m.gotRequests(request("eva"))
	m.gotRequests(request("eva", "leo\x1b[2J"))
	if s := content(m); announced() != 2 || !strings.Contains(s, "/accept leo@example.com") {
		t.Errorf("on screen:\n%s", s)
	}
	m.gotRequests(request("a", "b", "c", "d", "e"))
	if announced() != 3 || !strings.Contains(content(m), "5 people are asking to join") {
		t.Errorf("many at once:\n%s", content(m))
	}
}

func TestPrivacyOfNewChannelsIsNeverGuessed(t *testing.T) {
	m := offlineModel(t)
	for _, text := range []string{"/create", "/create dev privat", "/create dev private now", "/create dev public"} {
		if cmd := m.command(text); cmd != nil || !strings.Contains(content(m), "Usage: /create") {
			t.Errorf("%q creates a channel", text)
		}
	}
}

func TestLosingAChannelBeforeItsHistoryArrives(t *testing.T) {
	m := offlineModel(t)
	if _, cmd := m.Update(historyMsg{window: m.current, err: &client.Error{Status: 404, Message: "not a member"}}); cmd != nil {
		t.Error("it keeps trying")
	}
	if _, cmd := m.Update(historyMsg{window: m.current, err: errors.New("down")}); cmd == nil {
		t.Error("it does not try again after a network error")
	}
}

type memTokens struct {
	mu    sync.Mutex
	token string
}

func (m *memTokens) Load() (string, error) { m.mu.Lock(); defer m.mu.Unlock(); return m.token, nil }
func (m *memTokens) Save(t string) error   { m.mu.Lock(); defer m.mu.Unlock(); m.token = t; return nil }
func (m *memTokens) Delete() error         { return m.Save("") }

// chatServer is the real server, in another process.
type chatServer struct {
	t      *testing.T
	url    string
	dir    string
	config map[string]any
	stop   func()
	mu     sync.Mutex
	out    strings.Builder // everything it prints, logs included
}

var (
	codePattern = regexp.MustCompile(`code for (\S+): (\d{6})`)
	urlPattern  = regexp.MustCompile(`listening on (http://\S+:(\d+))`)
)

func startServer(t *testing.T, config map[string]any) *chatServer {
	t.Helper()
	s := &chatServer{t: t, dir: t.TempDir(), config: config}
	config["db"], config["port"], config["dev"] = filepath.Join(s.dir, "x.db"), 0, true
	s.start()
	t.Cleanup(func() { s.stop() })
	return s
}

// start can be called again after stop: it uses the same port and database.
func (s *chatServer) start() {
	s.t.Helper()
	data, err := json.Marshal(s.config)
	if err != nil {
		s.t.Fatal(err)
	}
	path := filepath.Join(s.dir, "httchat.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		s.t.Fatal(err)
	}
	cmd := exec.Command("bun", "src/index.ts", "--config", path)
	cmd.Dir = "../../server"
	output, input := io.Pipe()
	cmd.Stdout, cmd.Stderr = input, input
	if err := cmd.Start(); err != nil {
		s.t.Fatalf("cannot start the server (is bun installed?): %v", err)
	}
	ready, read := make(chan []string, 1), make(chan struct{})
	go func() {
		defer close(read)
		for lines := bufio.NewScanner(output); lines.Scan(); {
			s.mu.Lock()
			s.out.WriteString(lines.Text() + "\n")
			s.mu.Unlock()
			if m := urlPattern.FindStringSubmatch(lines.Text()); m != nil {
				ready <- m
			}
		}
	}()
	s.stop = sync.OnceFunc(func() { cmd.Process.Signal(os.Interrupt); cmd.Wait(); input.Close(); <-read })
	select {
	case m := <-ready:
		s.url = m[1]
		s.config["port"], _ = strconv.Atoi(m[2])
	case <-time.After(10 * time.Second):
		s.t.Fatal("the server does not start: " + s.output())
	}
}

func (s *chatServer) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// admit lets people in from the account of the admin, like the TUI does.
func (s *chatServer) admit(emails ...string) {
	s.t.Helper()
	c, err := client.New(s.url)
	if err != nil {
		s.t.Fatal(err)
	}
	admin, ctx := s.config["admin_email"].(string), s.t.Context()
	if err := c.RequestCode(ctx, admin); err != nil {
		s.t.Fatal(err)
	}
	if _, err := c.Login(ctx, admin, s.code(admin), "test"); err != nil {
		s.t.Fatal(err)
	}
	for _, email := range emails {
		if err := c.Admit(ctx, email, true); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := c.Logout(ctx); err != nil {
		s.t.Fatal(err)
	}
}

// code waits for the next code sent to an email. Each one is returned once.
func (s *chatServer) code(email string) string {
	s.t.Helper()
	for range 500 {
		if code := s.lastCode(email); code != "" {
			s.mu.Lock()
			defer s.mu.Unlock()
			rest := strings.ReplaceAll(s.out.String(), "code for "+email+": "+code, "used code")
			s.out.Reset()
			s.out.WriteString(rest)
			return code
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("there is no code for %s", email)
	return ""
}

func (s *chatServer) lastCode(email string) string {
	code := ""
	for _, m := range codePattern.FindAllStringSubmatch(s.output(), -1) {
		if m[1] == email {
			code = m[2]
		}
	}
	return code
}

// terminal drives a real TUI, without a screen.
type terminal struct {
	t *testing.T
	p *tea.Program
}

// probe answers with what is on screen, and lets a test look at the model.
type probe struct{ *model }
type screenRequest chan string
type inspect func(*model)

func (p probe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if r, ok := msg.(screenRequest); ok {
		r <- ansi.Strip(p.model.View().Content)
		return p, nil
	}
	if f, ok := msg.(inspect); ok {
		f(p.model)
		return p, nil
	}
	next, cmd := p.model.Update(msg)
	return probe{next.(*model)}, cmd
}

func openTerminal(t *testing.T, url string, tokens Tokens) *terminal {
	t.Helper()
	return openWith(t, testOptions(url, tokens))
}

func openWith(t *testing.T, opts Options) *terminal {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	p := tea.NewProgram(probe{newModel(ctx, opts)},
		tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithWindowSize(80, 24), tea.WithoutSignals())
	done := make(chan struct{})
	go func() { defer close(done); defer cancel(); p.Run() }() // like Run
	t.Cleanup(func() { p.Quit(); <-done })
	return &terminal{t, p}
}

func (x *terminal) screen() string {
	r := make(screenRequest, 1)
	x.p.Send(r)
	select {
	case s := <-r:
		return s
	case <-time.After(3 * time.Second):
		x.t.Fatal("the TUI does not respond")
		return ""
	}
}

func (x *terminal) waitFor(text string) string {
	x.t.Helper()
	deadline := time.Now().Add(10 * time.Second) // more than any retry
	for {
		s := x.screen()
		if strings.Contains(s, text) {
			return s
		}
		if time.Now().After(deadline) {
			x.t.Fatalf("%q does not appear in:\n%s", text, s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (x *terminal) enter(text string) {
	for _, r := range text {
		if r == '\b' {
			x.p.Send(tea.KeyPressMsg{Code: tea.KeyBackspace})
			continue
		}
		x.p.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	x.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
}

func TestAliasPickedInAnotherTerminal(t *testing.T) {
	s := startServer(t, map[string]any{"admin_email": "ana@example.com"})
	one, two := openTerminal(t, s.url, &memTokens{}), openTerminal(t, s.url, &memTokens{})
	for _, x := range []*terminal{one, two} {
		x.waitFor("Type your email")
		x.enter("ana@example.com")
		x.waitFor("Type the code")
		x.enter(s.code("ana@example.com"))
		x.waitFor("Pick your alias")
	}
	one.enter("ana")
	one.waitFor("● connected")
	two.enter("other")
	two.waitFor("● connected")
	two.waitFor("ana> ")
}

func TestTwoPeopleTalk(t *testing.T) {
	s := startServer(t, map[string]any{"admin_email": "ana@example.com"})
	anaTokens := &memTokens{}
	ana, luis := openTerminal(t, s.url, anaTokens), openTerminal(t, s.url, &memTokens{})

	ana.waitFor("Type your email")
	ana.enter("ana@example.com")
	ana.waitFor("Type the code")
	ana.enter("not-the-code")
	ana.waitFor("wrong or expired code")
	ana.enter(s.code("ana@example.com"))
	ana.waitFor("Pick your alias")
	ana.enter("ana")
	ana.waitFor("● connected")

	luis.waitFor("Type your email")
	luis.enter("luis@example.com")
	luis.waitFor("Type the code")
	// The admin lets luis in from the chat, and only then is there a code.
	ana.waitFor("luis@example.com is asking to join")
	if code := s.lastCode("luis@example.com"); code != "" {
		t.Error("there is a code for someone without access")
	}
	ana.enter("/requests")
	ana.waitFor("luis@example.com · since")
	ana.enter("/accept luis@example.com")
	ana.waitFor("luis@example.com can log in now.")
	luis.enter(s.code("luis@example.com"))
	luis.waitFor("Pick your alias")
	luis.enter("ANA")
	luis.waitFor("that alias is taken")
	luis.enter("\b\b\bluis")
	luis.waitFor("● connected")

	ana.enter("hi, luis")
	luis.waitFor("ana: hi, luis")
	luis.enter("//help is a command")
	for _, x := range []*terminal{ana, luis} {
		// Only the admin sees any email, and only in the requests to join.
		if s := x.waitFor("luis: /help is a command"); x == luis && strings.Contains(s, "@") {
			t.Errorf("an email is visible in the chat:\n%s", s)
		}
	}
	luis.enter("/accept eva@example.com")
	luis.waitFor("only the admin can do that")
	luis.enter("/nonsense")
	luis.waitFor("There is no /nonsense")

	// Another run with the same saved session: logs in by itself and sees the history.
	ana2 := openTerminal(t, s.url, anaTokens)
	ana2.waitFor("ana: hi, luis")
	ana2.waitFor("● connected")
	ana2.enter("/sessions")
	ana2.waitFor("this one")

	// Logging out goes back to login in both terminals that use the session.
	ana2.enter("/logout")
	for _, x := range []*terminal{ana, ana2} {
		x.waitFor("Type your email")
		left := make(chan int, 1)
		x.p.Send(inspect(func(m *model) { left <- len(m.windows) + len(m.home.entries) }))
		if n := <-left; n != 0 {
			t.Errorf("%d windows or notices are still in memory after logging out", n)
		}
	}
	if token, _ := anaTokens.Load(); token != "" {
		t.Error("the token is still saved")
	}
}
