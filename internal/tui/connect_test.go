package tui

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
)

// servers is what a terminal remembers about them: the last one and a session for each.
type servers struct {
	mu     sync.Mutex
	last   string
	tokens map[string]*memTokens
}

func (s *servers) options(server string) Options {
	return Options{
		Server:     server,
		SaveServer: func(server string) error { s.mu.Lock(); defer s.mu.Unlock(); s.last = server; return nil },
		Tokens: func(server string) Tokens {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.tokens == nil {
				s.tokens = map[string]*memTokens{}
			}
			if s.tokens[server] == nil {
				s.tokens[server] = &memTokens{}
			}
			return s.tokens[server]
		},
		Device: "test",
	}
}

func (s *servers) saved() string { s.mu.Lock(); defer s.mu.Unlock(); return s.last }

// otherWebsite is not an httchat server. It fails if anyone sends it a session.
func otherWebsite(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the session reached another server")
		}
		fmt.Fprint(w, "<!doctype html><title>Something else</title>")
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func bare(url string) string { return strings.TrimPrefix(url, "http://") }

func TestChoosingAServer(t *testing.T) {
	one := startPeopleServer(t)
	two := startServer(t, map[string]any{"admin_email": "luis@example.com"})
	website := otherWebsite(t)
	var mem servers

	// The first time it asks, and says what is wrong with an address.
	x := openWith(t, mem.options(""))
	x.waitFor("Type the address of an httchat server")
	x.enter("http://chat.example.com")
	x.waitFor("http:// only works for a server on this machine")
	erase := func() { x.press(tea.KeyHome, 0); x.press('k', tea.ModCtrl) }
	erase()
	x.enter(bare(website))
	x.waitFor("there is no httchat server at " + website)
	if mem.saved() != "" {
		t.Error("it saved a server that does not work")
	}
	erase()
	x.enter(bare(one.url))
	x.waitFor("Type your email to log in to " + one.url)
	if mem.saved() != one.url {
		t.Errorf("saved: %q", mem.saved())
	}

	// There is a way back before logging in.
	x.press(tea.KeyEscape, 0)
	x.waitFor("> " + one.url)
	x.enter("")
	x.waitFor("Type your email")
	x.enter("luis@example.com")
	x.waitFor("Type the code")
	x.enter(one.code("luis@example.com"))
	x.waitFor("Pick your alias")
	x.enter("luis")
	x.waitFor("● connected")

	// From the chat, a server that fails the check changes nothing.
	x.enter("/connect")
	x.waitFor("Usage: /connect <server>. You are on " + one.url)
	x.enter("/connect " + one.url)
	x.waitFor("You are already on " + one.url)
	x.enter("/connect " + website)
	x.waitFor("there is no httchat server at " + website)
	x.enter("still here")
	x.waitFor("luis: still here")

	// The other person is told that the private conversation is over.
	ana := one.join("ana")
	x.enter("/msg ana")
	ana.waitFor("luis wants to talk")
	ana.enter("/accept luis")
	ana.waitFor("Verification code")
	x.waitFor("Verification code")
	x.enter("/connect " + bare(two.url))
	x.waitFor("Type your email to log in to " + two.url)
	ana.waitFor("luis closed the conversation")
	if mem.saved() != two.url {
		t.Errorf("saved: %q", mem.saved())
	}
	x.enter("luis@example.com")
	x.waitFor("Type the code")
	x.enter(two.code("luis@example.com"))
	x.waitFor("Pick your alias")
	x.enter("other")
	x.waitFor("● connected")
	x.enter("hello, two")
	if s := x.waitFor("other: hello, two"); strings.Contains(s, "still here") {
		t.Errorf("the first server is still on screen:\n%s", s)
	}

	// Each server keeps its session, so going back needs no code.
	x.enter("/connect " + one.url)
	if s := x.waitFor("luis: still here"); strings.Contains(s, "hello, two") {
		t.Errorf("the second server is still on screen:\n%s", s)
	}
	x.waitFor("● connected")
	again := openWith(t, mem.options(mem.saved()))
	again.waitFor("luis: still here")
}

func TestASavedServerThatIsNotThereAnyMore(t *testing.T) {
	website := otherWebsite(t)
	var mem servers
	tokens := mem.options("").Tokens(website)
	tokens.Save("secret") // otherWebsite complains if it receives it
	x := openWith(t, mem.options(website))
	x.waitFor("there is no httchat server at " + website)
	x.waitFor("> " + website)
	if token, _ := tokens.Load(); token != "secret" {
		t.Error("the session was forgotten, and the server may come back")
	}

	// One that is down may come back, but nobody has to wait for it.
	x = openWith(t, mem.options("http://127.0.0.1:1"))
	x.waitFor("cannot connect to the server; it may be down. Retrying…")
	x.press(tea.KeyEscape, 0)
	x.waitFor("> http://127.0.0.1:1")

	x = openWith(t, mem.options("not an address"))
	x.waitFor("invalid server address")
	x.waitFor("> not an address")
}

func TestLateAnswersDoNotLeaveTheServerScreen(t *testing.T) {
	m := newModel(t.Context(), testOptions("http://127.0.0.1:1", &memTokens{}))
	var late []tea.Msg
	for _, msg := range []tea.Msg{checkedMsg{client: m.client}, checkedMsg{err: errors.New("down")}, retryStartMsg{}, startedMsg{}} {
		late = append(late, m.inSession(func() tea.Msg { return msg })())
	}
	press(m, tea.KeyEscape)
	for _, msg := range late {
		if _, cmd := m.Update(msg); cmd != nil || m.screen != screenServer || m.err != "" {
			t.Errorf("%+v does something on the server screen", msg)
		}
	}
}

// What is in flight when the server changes must reach neither the new server nor its screen.
func TestNothingOfOneServerReachesTheNext(t *testing.T) {
	var mu sync.Mutex
	paths := map[string][]string{}
	listen := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			paths[name] = append(paths[name], r.URL.Path)
			fmt.Fprintf(w, `{"name":"httchat","api":%d}`, api.Version)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	old, next := listen("old"), listen("next")
	var mem servers
	m := newModel(t.Context(), mem.options(old))
	m.width, m.blurred = 50, true
	m.Update(loggedInMsg{user: api.User{Alias: "ana"}})
	m.gotChannels([]api.Channel{{Name: "general", Member: true}})
	slow := m.write("for the old one") // it has not left yet
	closed := m.inSession(func() tea.Msg { return answerMsg{err: &client.Error{Status: 401, Code: api.ErrUnauthorized}} })

	typeText(m, "/connect "+next)
	check := pressEnter(m)
	typeText(m, "half a sentence")
	if cmd := pressEnter(m); cmd != nil || m.input.Value() != "half a sentence" {
		t.Error("Enter does something while connecting")
	}
	_, change := m.Update(answers(check)[0])
	if cmd := pressEnter(m); cmd != nil {
		t.Error("Enter does something just before the change")
	}
	taken, _ := m.Update(answers(change)[0])
	n := taken.(*model)
	if n == m || n.client.Server() != next || n.input.Value() != "" || len(n.windows) != 0 || n.width != 50 || !n.blurred {
		t.Fatalf("the new model: %+v", n)
	}
	for _, msg := range append(answers(slow), closed()) {
		if _, cmd := n.Update(msg); cmd != nil || n.screen != screenStart {
			t.Errorf("%+v does something on the new server", msg)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(paths["old"], "/v1/channels/general/messages") || slices.ContainsFunc(paths["next"], func(p string) bool { return p != "/v1/server" }) {
		t.Errorf("requests: %v", paths)
	}
}

func TestQuittingWhileConnecting(t *testing.T) {
	m := offlineModel(t)
	m.invite("luis") // it has to say goodbye, so quitting takes a while
	m.command("/connect localhost:2")
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.then == nil {
		t.Fatal("it does not wait")
	}
	c, err := client.New("localhost:2")
	if err != nil {
		t.Fatal(err)
	}
	m.Update(m.inSession(func() tea.Msg { return checkedMsg{client: c} })())
	if msg := m.finishClosing()(); msg != tea.Quit() {
		t.Errorf("instead of quitting: %+v", msg)
	}
}

func TestAServerThatCannotBeSaved(t *testing.T) {
	m := offlineModel(t)
	taken, _ := m.Update(m.inSession(func() tea.Msg { return switchMsg{"http://127.0.0.1:2", errors.New("read-only")} })())
	n := taken.(*model)
	n.Update(startedMsg{token: "x", user: api.User{Alias: "ana"}})
	n.gotChannels([]api.Channel{{Name: "general"}})
	n.Update(historyMsg{window: n.current})
	if s := content(n); !strings.Contains(s, "The server could not be saved") {
		t.Errorf("the warning is not visible:\n%s", s)
	}
}
