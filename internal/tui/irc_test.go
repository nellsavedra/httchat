package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nellsavedra/httchat/internal/api"
)

func TestMentions(t *testing.T) {
	for text, want := range map[string]int{
		"hi ana":       1,
		"@Ana, look":   1,
		"ANA.":         1,
		"ana and ana":  2,
		"ana's turn":   1,
		"banana":       0,
		"mañana":       0,
		"anaïs":        0,
		"ana-b":        0,
		"ana_b and x2": 0,
	} {
		if got := len(mentions(text, "ana")); got != want {
			t.Errorf("%q: %d mentions, want %d", text, got, want)
		}
	}
	if got := mentions("hi @ana", "ana"); len(got) != 1 || got[0] != [2]int{3, 7} {
		t.Errorf("the @ is part of it: %v", got)
	}
}

func TestMessageLines(t *testing.T) {
	for _, c := range []struct {
		alias, text, want string
		forMe             bool
	}{
		{"luis", "hi ana", "luis: hi ana", true},
		{"luis", "/me waves at Ana", "* luis waves at Ana", true},
		{"luis", "/me", "luis: /me", false},
		{"ana", "I am ana", "ana: I am ana", false}, // one's own messages
		{"luis", "\x1b[31mana\x1b[0m", "luis: ana", true},
	} {
		line, forMe := messageLine(&api.Message{Alias: c.alias, Text: c.text}, "ana")
		if ansi.Strip(line) != c.want || forMe != c.forMe {
			t.Errorf("%s: %q: %q, %v", c.alias, c.text, ansi.Strip(line), forMe)
		}
	}
}

// What names the user is counted apart and rings, unless they are looking at it.
func TestMessagesForMe(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general", Member: true}, {Name: "dev", Member: true}})
	general, dev := m.windows[0], m.windows[1]
	general.loaded, dev.loaded = true, true

	if cmd := m.gotMessage(message(1, "general", "ana, are you there?")); cmd != nil {
		t.Error("it rings for what is on screen")
	}
	m.markRead()
	if cmd := m.gotMessage(message(2, "dev", "nothing for her")); cmd != nil {
		t.Error("it rings for any message")
	}
	if m.windowTitle() != "httchat" {
		t.Errorf("title: %q", m.windowTitle())
	}
	if cmd := m.gotMessage(message(3, "dev", "@ana look")); !rings(cmd) {
		t.Error("it does not ring for a mention in another window")
	}
	if m.forMe(dev) != 1 || m.unreadCount(dev) != 2 || m.windowTitle() != "(1) httchat" {
		t.Errorf("for me: %d of %d, title %q", m.forMe(dev), m.unreadCount(dev), m.windowTitle())
	}
	if s := m.View().Content; !strings.Contains(s, redText.Bold(true).Render("(2)")) {
		t.Errorf("the count does not stand out:\n%q", s)
	}
	m.Update(tea.BlurMsg{})
	if cmd := m.gotMessage(message(4, "general", "ana?")); !rings(cmd) {
		t.Error("it does not ring with the terminal in the background")
	}
	w := m.open(newWindow(api.Channel{}, "luis"))
	if cmd := m.arrived(w, api.Message{Alias: "luis", Text: "psst"}); !rings(cmd) {
		t.Error("it does not ring for a private message")
	}
}

func rings(cmd tea.Cmd) bool {
	for _, msg := range answers(cmd) {
		if raw, ok := msg.(tea.RawMsg); ok && raw.Msg == "\a" {
			return true
		}
	}
	return false
}

func TestTabCompletes(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general", Member: true}, {Name: "dev", Member: true}})
	general := m.windows[0]
	m.Update(historyMsg{window: general, list: []api.Message{
		{ID: 1, Channel: "general", Alias: "lola", Text: "hi"},
		{ID: 2, Channel: "general", Alias: "luis", Text: "hi"},
		{ID: 3, Channel: "general", Alias: "ana", Text: "hi"},
	}})
	m.input.Reset()
	for _, c := range []struct {
		typed string
		tabs  int
		want  string
	}{
		{"l", 1, "luis: "}, // who wrote last goes first
		{"l", 2, "lola: "},
		{"l", 3, "luis: "},
		{"LU", 1, "luis: "},
		{"hi lo", 1, "hi lola "},
		{"hi @lu", 1, "hi @luis "},
		{"/jo", 1, "/join "},
		{"/join #de", 1, "/join #dev "},
		{"a", 1, "a"}, // the user does not complete to themselves, so the window changes
	} {
		m.activate(general)
		m.input.SetValue(c.typed)
		m.input.CursorEnd()
		for range c.tabs {
			press(m, tea.KeyTab)
		}
		if got := general.draft; m.current != general {
			if c.want != c.typed {
				t.Errorf("%q: the window changed", c.typed)
			}
			if got != c.typed {
				t.Errorf("%q: the draft is %q", c.typed, got)
			}
			continue
		}
		if got := m.input.Value(); got != c.want {
			t.Errorf("%q and Tab %d times: %q, want %q", c.typed, c.tabs, got, c.want)
		}
	}

	// With nothing to complete, Tab goes to the next window, as before.
	m.activate(general)
	m.input.SetValue("hi luis ")
	m.input.CursorEnd()
	press(m, tea.KeyTab)
	if m.current == general {
		t.Error("Tab after a space does not change the window")
	}
}

func TestWindowsByNumber(t *testing.T) {
	m := offlineModel(t)
	m.gotChannels([]api.Channel{{Name: "general", Member: true}, {Name: "dev", Member: true}})
	m.Update(tea.KeyPressMsg{Code: '2', Mod: tea.ModAlt})
	if m.current != m.windows[1] {
		t.Errorf("Alt+2 goes to %s", m.current.title())
	}
	m.Update(tea.KeyPressMsg{Code: '9', Mod: tea.ModAlt})
	if m.current != m.windows[1] {
		t.Errorf("Alt+9 without a ninth window goes to %s", m.current.title())
	}
}

// What was sent comes back with Ctrl+P, only in the window where it was sent.
func TestWhatWasSentComesBack(t *testing.T) {
	m := offlineModel(t)
	general := m.current
	w := m.open(newWindow(api.Channel{}, "luis"))
	for _, text := range []string{"/who", "/code", "/code"} {
		typeText(m, text)
		pressEnter(m)
	}
	ctrl := func(r rune) { m.Update(tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl}) }
	typeText(m, "half")
	for _, want := range []string{"/code", "/who", "/who"} {
		ctrl('p')
		if got := m.input.Value(); got != want {
			t.Errorf("back: %q, want %q", got, want)
		}
	}
	for _, want := range []string{"/code", "half", "half"} {
		ctrl('n')
		if got := m.input.Value(); got != want {
			t.Errorf("forward: %q, want %q", got, want)
		}
	}
	m.input.Reset()
	m.activate(w)
	ctrl('p')
	if got := m.input.Value(); got != "" {
		t.Errorf("another window has %q", got)
	}
	m.activate(general)
	ctrl('p')
	if got := m.input.Value(); got != "/code" {
		t.Errorf("back in the first window: %q", got)
	}
}

func TestIRCCommands(t *testing.T) {
	m := offlineModel(t)
	typeText(m, "/me waves")
	cmd := pressEnter(m)
	var sent *sentMsg
	for _, msg := range answers(cmd) {
		if s, ok := msg.(sessionMsg); ok {
			if s, ok := s.msg.(sentMsg); ok {
				sent = &s
			}
		}
	}
	if sent == nil || sent.text != "/me waves" {
		t.Errorf("/me sends %+v", sent)
	}

	m = offlineModel(t)
	m.gotMessage(message(1, "general", "something"))
	typeText(m, "/clear")
	pressEnter(m)
	if s := content(m); strings.Contains(s, "something") {
		t.Errorf("/clear leaves:\n%s", s)
	}
	typeText(m, "/names")
	pressEnter(m)
	if s := content(m); strings.Contains(s, "There is no") {
		t.Errorf("/names is not /who:\n%s", s)
	}
}
