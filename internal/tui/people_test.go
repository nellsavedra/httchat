package tui

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
	"github.com/nellsavedra/httchat/internal/private"
)

// Tests with several real terminals and the real server.

func startPeopleServer(t *testing.T) *chatServer {
	s := startServer(t, map[string]any{"admin_email": "ana@example.com"})
	s.admit("luis@example.com", "eva@example.com")
	return s
}

// join opens a terminal and logs in. The first time, it picks the alias.
func (s *chatServer) join(alias string) *terminal {
	s.t.Helper()
	email := strings.ToLower(alias) + "@example.com"
	x := openTerminal(s.t, s.url, &memTokens{})
	x.waitFor("Type your email")
	x.enter(email)
	x.waitFor("Type the code")
	x.enter(s.code(email))
	for !strings.Contains(x.screen(), "/help") {
		if strings.Contains(x.screen(), "Pick your alias") {
			x.enter(alias)
			x.waitFor("/help")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return x
}

func (x *terminal) press(code rune, mod tea.KeyMod) {
	x.p.Send(tea.KeyPressMsg{Code: code, Mod: mod})
}

// typed writes without pressing Enter.
func (x *terminal) typed(text string) {
	for _, r := range text {
		x.p.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// model runs f inside the program, where it can look at everything.
func (x *terminal) model(f func(*model)) {
	done := make(chan struct{})
	x.p.Send(inspect(func(m *model) { defer close(done); f(m) }))
	<-done
}

// never checks that something does not show up for a while.
func (x *terminal) never(text string) {
	x.t.Helper()
	for range 20 {
		if s := x.screen(); strings.Contains(s, text) {
			x.t.Fatalf("%q appears in:\n%s", text, s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChannels(t *testing.T) {
	s := startPeopleServer(t)
	ana, luis := s.join("ana"), s.join("luis")

	ana.enter("/create dev private")
	ana.waitFor("This channel is yours")
	ana.waitFor("── #dev · private channel")
	ana.enter("only for members")
	ana.waitFor("ana: only for members")
	luis.enter("/channels")
	if s := luis.waitFor("#general · you are in it"); strings.Contains(s, "dev") {
		t.Errorf("the private channel is visible:\n%s", s)
	}
	luis.enter("/join dev")
	luis.waitFor("that channel does not exist or you are not a member")

	ana.enter("/invite @luis")
	ana.waitFor("luis is now in #dev.")
	luis.waitFor("You are now in #dev")
	if s := luis.screen(); !strings.Contains(s, "── #general") {
		t.Errorf("the window changed by itself:\n%s", s)
	}
	luis.press(tea.KeyTab, 0)
	luis.waitFor("ana: only for members")
	luis.enter("/invite eva")
	luis.waitFor("only the owner of the channel can do that")
	luis.enter("/who")
	luis.waitFor("#dev: ana (owner), luis")

	// Removed while typing: the text stays, and goes nowhere.
	luis.typed("a secret for dev")
	ana.enter("/kick luis")
	luis.waitFor("You are no longer in #dev")
	luis.enter("")
	luis.waitFor("Not sent")
	luis.waitFor("luis> a secret for dev")
	ana.enter("after luis left")
	ana.waitFor("ana: after luis left")
	luis.never("after luis left")

	// Back in: the history is complete again.
	ana.enter("/invite luis")
	luis.waitFor("ana: after luis left")
	luis.enter("")
	ana.waitFor("luis: a secret for dev")
	luis.enter("/leave")
	luis.waitFor("── #general ─")
	ana.enter("/leave")
	ana.waitFor("the owner of a channel cannot leave it")

	// Public channels are in the list, and anyone can join them.
	ana.enter("/create Open")
	ana.waitFor("── #open ─")
	luis.enter("/channels")
	luis.waitFor("#open · of ana")
	luis.enter("/join #open")
	luis.waitFor("── #open ─")
	luis.enter("hi, everyone")
	ana.waitFor("luis: hi, everyone")
}

func TestModeration(t *testing.T) {
	s := startPeopleServer(t)
	ana, luis, eva := s.join("ana"), s.join("luis"), s.join("eva")
	all := []*terminal{ana, luis, eva}
	luis.enter("/create dev")
	luis.waitFor("── #dev ─")
	for _, x := range []*terminal{ana, eva} {
		x.enter("/join dev")
		x.waitFor("── #dev ─")
	}

	// The author, the owner of the channel, and the admin.
	for _, text := range []string{"first one", "second one", "third one"} {
		eva.enter(text)
		for _, x := range all {
			x.waitFor("eva: " + text)
		}
	}
	eva.enter("/delete luis")
	eva.waitFor("There is no message from luis here")
	luis.enter("/delete eva second")
	ana.enter("/delete eva first")
	for _, x := range all {
		x.waitFor("luis deleted a message from eva.")
		x.waitFor("ana deleted a message from eva.")
	}
	eva.enter("/delete")
	for _, x := range all {
		if s := x.waitFor("eva deleted a message."); strings.Contains(s, " one") {
			t.Errorf("the text is still there:\n%s", s)
		}
	}
	luis.enter("from luis")
	eva.waitFor("luis: from luis")
	eva.enter("/delete luis")
	eva.waitFor("only the owner of the channel and the admin can do that")

	eva.enter("/ban luis")
	eva.waitFor("only the owner of the channel and the admin can do that")
	luis.enter("/ban ana")
	luis.waitFor("the admin cannot be banned")
	luis.enter("/ban eva")
	luis.waitFor("eva is banned from #dev.")
	eva.waitFor("You are no longer in #dev")
	eva.enter("/join dev")
	eva.waitFor("you are banned from that channel")
	ana.enter("/unban eva")
	ana.waitFor("eva is not banned from #dev.")
	eva.enter("/join dev")
	eva.waitFor("luis: from luis")

	luis.enter("/block eva")
	luis.waitFor("only the admin can do that")
	ana.enter("/block eva")
	ana.waitFor("eva is blocked")
	eva.waitFor("Your session was closed. Log in again.")
	eva.enter("eva@example.com")
	eva.waitFor("Type the code")
	time.Sleep(100 * time.Millisecond)
	if code := s.lastCode("eva@example.com"); code != "" {
		t.Error("someone who is blocked gets a code")
	}
	ana.enter("/unblock eva")
	ana.waitFor("eva can log in again.")
	s.join("eva").waitFor("#dev")
}

func TestUnreadMessagesSurviveClosingTheClient(t *testing.T) {
	s := startPeopleServer(t)
	ana, luis := s.join("ana"), s.join("luis")
	ana.enter("/create dev")
	ana.waitFor("── #dev ─")
	luis.enter("/join dev")
	luis.waitFor("── #dev ─")
	ana.enter("already seen")
	luis.waitFor("ana: already seen")
	luis.press(tea.KeyTab, 0)
	luis.waitFor("── #general")
	time.Sleep(markDelay + 100*time.Millisecond) // until the server knows
	luis.press('c', tea.ModCtrl)
	luis.p.Wait()

	for _, text := range []string{"one", "two", "three"} {
		ana.enter(text)
		ana.waitFor("ana: " + text)
	}
	ana.enter("/delete ana two")
	ana.waitFor("ana deleted a message.")
	ana.press(tea.KeyTab, 0)
	ana.waitFor("── #general")
	ana.enter("hello")
	ana.waitFor("ana: hello")

	one, two := s.join("luis"), s.join("luis")
	for _, x := range []*terminal{one, two} {
		x.waitFor("#dev(2)")
	}
	one.waitFor("There is 1 new message.")
	// Reading it in one of the terminals is enough.
	one.press(tea.KeyTab, 0)
	if s := one.waitFor("New since the last time:"); !regexp.MustCompile(`ana: already seen\s+--  New since the last time:\s+\S+ ana: one\s+\S+ ana: three`).MatchString(s) {
		t.Errorf("on screen:\n%s", s)
	}
	two.waitFor("#general #dev ")
}

var codeOnScreen = regexp.MustCompile(`Verification code: ([A-Z2-7]{4}(?:-[A-Z2-7]{4}){3})`)

func (x *terminal) code() string {
	x.t.Helper()
	m := codeOnScreen.FindStringSubmatch(x.waitFor("Verification code: "))
	if m == nil {
		x.t.Fatalf("there is no code in:\n%s", x.screen())
	}
	return m[1]
}

func TestAPrivateConversationLeavesNoTrace(t *testing.T) {
	s := startPeopleServer(t)
	ana, luis, eva := s.join("ana"), s.join("Luis"), s.join("eva")
	ana.enter("this one is stored")
	luis.waitFor("ana: this one is stored")

	ana.enter("/msg luis") // written in another way
	ana.waitFor("Waiting for luis to accept")
	ana.enter("too early")
	ana.waitFor("has not joined the conversation yet")
	ana.enter("\b\b\b\b\b\b\b\b\b") // it was still in the input
	luis.waitFor("ana wants to talk in private. /accept ana or /decline ana.")
	luis.enter("/accept")
	if a, l := ana.code(), luis.code(); a != l {
		t.Errorf("the codes are different: %s and %s", a, l)
	}
	ana.waitFor("── @Luis · private, end-to-end encrypted")

	var id string
	ana.model(func(m *model) { id = m.current.talk.ID })
	ana.enter("the first secret")
	luis.waitFor("ana: the first secret")
	luis.enter("/who")
	luis.waitFor("That only works in a channel")
	luis.enter("//the second secret")
	ana.waitFor("Luis: /the second secret")

	// The server goes down in the middle and comes back: the keys and what could
	// not be sent are still in the clients.
	s.stop()
	ana.waitFor("offline, retrying")
	ana.enter("the third secret")
	ana.enter("the fourth secret")
	ana.waitFor("2 messages not confirmed by Luis")
	s.start()
	luis.waitFor("ana: the third secret")
	luis.waitFor("ana: the fourth secret")
	ana.waitFor("── @Luis · private, end-to-end encrypted")
	luis.enter("the fifth secret")
	ana.waitFor("Luis: the fifth secret")

	// Typed text belongs to its window.
	ana.typed("the sixth secret")
	ana.press(tea.KeyTab, tea.ModShift)
	if s := ana.waitFor("── #general"); strings.Contains(s, "secret") {
		t.Errorf("what was being typed came along:\n%s", s)
	}
	ana.press(tea.KeyTab, 0)
	ana.waitFor("ana> the sixth secret")
	ana.enter("")
	luis.waitFor("ana: the sixth secret")

	luis.enter("/leave")
	luis.waitFor("── #general")
	ana.waitFor("Luis closed the conversation")
	ana.enter("nobody is there")
	ana.waitFor("Not sent: there is no conversation")
	for _, x := range []*terminal{ana, luis, eva} {
		x.model(func(m *model) {
			for _, w := range m.windows {
				if w.talk.live() {
					t.Error("a conversation is still open")
				}
			}
		})
	}
	eva.never("secret")
	eva.never("wants to talk")

	// Nothing on the server: not the texts, not even who talked to whom or when.
	s.stop()
	stored := ""
	files, _ := filepath.Glob(filepath.Join(s.dir, "x.db*"))
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		stored += string(data)
	}
	if !strings.Contains(stored, "this one is stored") {
		t.Fatal("the database was not read, so this test proves nothing")
	}
	logs := s.output()
	if !strings.Contains(logs, "POST /v1/private/:alias 202") {
		t.Fatalf("the logs were not read, so this test proves nothing:\n%s", logs)
	}
	for _, trace := range []string{"secret", id} {
		if strings.Contains(stored, trace) {
			t.Errorf("%q is in the database", trace)
		}
		if strings.Contains(logs, trace) {
			t.Errorf("%q is in the logs", trace)
		}
	}
}

func TestInvitationsThatGoNowhere(t *testing.T) {
	s := startPeopleServer(t)
	ana := s.join("ana")
	ana.enter("/msg nobody")
	ana.waitFor("nobody has that alias")
	ana.enter("/leave")
	ana.enter("/msg ANA")
	ana.waitFor("with yourself")
	luis := s.join("luis")

	ana.enter("/msg luis")
	luis.waitFor("ana wants to talk")
	ana.enter("/leave")
	luis.waitFor("ana is no longer waiting")
	luis.enter("/accept")
	luis.waitFor("There is no invitation to answer")

	ana.enter("/msg luis")
	luis.waitFor("/decline ana")
	luis.enter("/decline")
	ana.waitFor("luis declined the conversation")

	// Quitting says goodbye, and from then on there is nobody to talk to.
	ana.enter("/msg luis")
	luis.waitFor("@ana(1)")
	luis.enter("/accept ana")
	luis.code()
	ana.code()
	luis.press('c', tea.ModCtrl)
	ana.waitFor("luis closed the conversation")
	luis.p.Wait()
	time.Sleep(100 * time.Millisecond) // until the server notices
	ana.enter("/msg luis")
	ana.waitFor("Not started: that person is not connected")
}

func TestBothInviteAtTheSameTime(t *testing.T) {
	s := startPeopleServer(t)
	ana, luis := s.join("ana"), s.join("luis")
	ana2 := s.join("ana") // another terminal, where nobody is looking
	for range 5 {
		go ana.enter("/msg luis")
		luis.enter("/msg ana")
		ana.waitFor("private, end-to-end encrypted")
		luis.waitFor("private, end-to-end encrypted")
		if a, l := ana.code(), luis.code(); a != l {
			t.Fatalf("the codes are different: %s and %s", a, l)
		}
		ana.enter("hi, luis")
		luis.waitFor("ana: hi, luis")
		ana2.model(func(m *model) {
			if w := m.privateWindow("luis"); w != nil && w.invitation != nil {
				t.Error("the other terminal still shows an invitation")
			}
		})
		ana.enter("/leave")
		luis.waitFor("ana closed the conversation")
		luis.enter("/leave")
		luis.waitFor("── #general")
	}
}

func TestTheFirstDeviceToAcceptGetsTheConversation(t *testing.T) {
	s := startPeopleServer(t)
	ana, one, two := s.join("ana"), s.join("luis"), s.join("luis")
	ana.enter("/msg luis")
	one.waitFor("ana wants to talk")
	two.waitFor("ana wants to talk")
	two.enter("/accept")
	two.code()
	one.press(tea.KeyTab, 0)
	one.waitFor("Answered ana on another of your devices")
	ana.enter("for one device")
	two.waitFor("ana: for one device")
	one.never("for one device")

	// A new conversation replaces the old one, for example if it was lost.
	one.enter("/msg ana")
	ana.waitFor("luis wants to talk in private")
	ana.enter("/accept")
	two.waitFor("ana closed the conversation")
	one.code()
	ana.enter("now for the other")
	one.waitFor("ana: now for the other")
	two.never("now for the other")
}

// A conversation belongs to the person who started it, whoever knows its id.
func TestOthersCannotInterfere(t *testing.T) {
	m := offlineModel(t)
	m.invite("luis")
	id := m.current.talk.ID
	for _, kind := range []string{private.Close, private.Accept, private.Message} {
		m.gotPacket(api.PrivateEvent{From: "eva", PrivateRequest: api.PrivateRequest{Conversation: id, Kind: kind}})
	}
	if m.current.talk.State() != private.Inviting || len(m.windows) != 2 {
		t.Error("someone else changed the conversation")
	}
	m.gotPacket(api.PrivateEvent{From: "eva", PrivateRequest: api.PrivateRequest{Conversation: "x", Kind: private.Open, Payload: "broken"}})
	if len(m.windows) != 2 {
		t.Error("a broken invitation opens a window")
	}
}

func TestAnInvitationNobodySawIsForgotten(t *testing.T) {
	m := offlineModel(t)
	m.invite("luis")
	w, old := m.current, m.current.talk
	m.packetSent(packetMsg{old, &client.Error{Status: 409, Code: api.ErrOffline, Message: "not connected"}})
	if w.talk != nil || m.retryTalk(old) != nil {
		t.Error("it is still being sent")
	}
	// But one that could not even reach the server is tried again.
	m.invite("luis")
	m.packetSent(packetMsg{w.talk, os.ErrDeadlineExceeded})
	if !w.talk.live() || m.retryTalk(w.talk) == nil {
		t.Error("it is not sent again")
	}
}

// The server accepts the connection and then does not answer.
func TestQuittingDoesNotWaitForever(t *testing.T) {
	for _, times := range []int{1, 2} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/server":
				fmt.Fprintf(w, `{"name":"httchat","api":%d}`, api.Version)
			case "/v1/me":
				fmt.Fprint(w, `{"alias":"ana"}`)
			case "/v1/channels/general/messages":
				fmt.Fprint(w, `[]`)
			case "/v1/stream":
				fmt.Fprint(w, "event: channels\nid: 0\ndata: [{\"name\":\"general\"}]\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			default:
				io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}
		}))
		t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
		x := openTerminal(t, srv.URL, &memTokens{token: "saved"})
		x.waitFor("/help")
		x.enter("/msg luis")
		x.waitFor("waiting for luis")
		start := time.Now()
		for range times {
			x.press('c', tea.ModCtrl)
		}
		x.p.Wait()
		if took := time.Since(start); took > 2*closeTimeout || (times == 1) != (took >= closeTimeout) {
			t.Errorf("after pressing Ctrl+C %d times it took %v", times, took)
		}
	}
	// With nothing to close there is nothing to wait for.
	m := offlineModel(t)
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Error("it does not quit right away")
	}
}

// invitationFrom is the packet that invites ana, the user of offlineModel.
func invitationFrom(t *testing.T, alias string) api.PrivateEvent {
	t.Helper()
	c, err := private.Invite(alias, "ana")
	if err != nil {
		t.Fatal(err)
	}
	kind, payload, _ := c.Next()
	return api.PrivateEvent{From: alias, PrivateRequest: api.PrivateRequest{Conversation: c.ID, Kind: kind, Payload: payload}}
}

// What was sent just before the network dropped may be lost without anyone knowing.
func TestLostPacketsAreSentAgain(t *testing.T) {
	m := offlineModel(t)
	m.invite("luis")
	ours := m.current.talk
	sentAgain := func(when string) {
		t.Helper()
		if !ours.sending || ours.State() != private.Inviting {
			t.Errorf("%s, the invitation is not sent again", when)
		}
		m.packetSent(packetMsg{talk: ours})
	}
	sentAgain("at the start")
	if ours.sending {
		t.Fatal("it is sent all the time")
	}
	m.connected = false
	m.gotChannels([]api.Channel{{Name: "general"}})
	sentAgain("on reconnecting")
	// They would not be inviting us if ours had arrived.
	m.gotPacket(invitationFrom(t, "luis"))
	sentAgain("when the other person invites too")
	if m.current.invitation != nil {
		t.Error("both invitations stand")
	}

	// A declined invitation that keeps arriving means they do not know.
	theirs := invitationFrom(t, "eva")
	m.gotPacket(theirs)
	m.command("/decline eva")
	if cmd := m.gotPacket(theirs); cmd == nil || m.privateWindow("eva") != nil {
		t.Error("a declined invitation comes back")
	}
	// And when they decline ours, their other devices have to know.
	if cmd := m.gotPacket(api.PrivateEvent{From: "luis", PrivateRequest: api.PrivateRequest{Conversation: ours.ID, Kind: private.Close}}); cmd == nil || ours.State() != private.Closed {
		t.Error("their other devices still show the invitation")
	}
}

func step(from, id, kind string) api.PrivateEvent {
	return api.PrivateEvent{From: from, PrivateRequest: api.PrivateRequest{Conversation: id, Kind: kind}}
}

func TestInvitationsOnSeveralDevices(t *testing.T) {
	m := offlineModel(t)
	// Two terminals of luis, and both keep repeating their invitation.
	one, two := invitationFrom(t, "luis"), invitationFrom(t, "luis")
	m.gotPacket(one)
	w := m.privateWindow("luis")
	if cmd := m.gotPacket(two); cmd == nil || w.invitation.ID != two.Conversation {
		t.Fatal("the last invitation does not replace the first one")
	}
	notices := len(w.entries) + len(m.current.entries)
	for range 3 {
		if m.gotPacket(one) == nil {
			t.Error("the first terminal is not told that its invitation is over")
		}
		m.gotPacket(two)
	}
	if n := len(w.entries) + len(m.current.entries); w.invitation.ID != two.Conversation || n != notices {
		t.Errorf("they keep replacing each other: %d notices, there were %d", n, notices)
	}

	// Cancelled: it goes away, and a late copy does not bring it back.
	m.gotPacket(step("luis", two.Conversation, private.Close))
	m.gotPacket(two)
	if w.invitation != nil {
		t.Error("the invitation is still there")
	}

	// Answered on another device: it goes away without closing it for everyone.
	three := invitationFrom(t, "luis")
	m.gotPacket(three)
	m.gotPacket(step("luis", three.Conversation, private.Message))
	if cmd := m.gotPacket(three); cmd != nil || w.invitation != nil {
		t.Error("a conversation on another device is still in this one")
	}
}

func TestTheInvitationThatGivesWayIsCancelled(t *testing.T) {
	m := offlineModel(t)
	m.invite("al") // before "ana", so the invitation of al stands
	ours := m.current.talk
	m.packetSent(packetMsg{talk: ours})
	theirs := invitationFrom(t, "al")
	m.gotPacket(theirs)
	if now := m.current.talk; now.ID != theirs.Conversation || now.State() != private.Accepting || !now.sending {
		t.Errorf("state %v", now.State())
	}
	if ours.State() != private.Closed || !ours.sending {
		t.Error("the other devices of al still show our invitation")
	}
	// An answer to ours that was already on its way gets a goodbye.
	if m.gotPacket(step("al", ours.ID, private.Accept)) == nil {
		t.Error("whoever answered our invitation waits forever")
	}
}

func TestReplacingAConversationTellsWhatWasLost(t *testing.T) {
	m := offlineModel(t)
	first := invitationFrom(t, "luis")
	m.gotPacket(first)
	m.command("/accept luis")
	// As if luis had answered.
	c, err := private.Invite("ana", "luis")
	if err != nil {
		t.Fatal(err)
	}
	kind, payload, _ := c.Next()
	other, err := private.Invitation("luis", "ana", c.ID, payload)
	if err != nil || other.Accept() != nil {
		t.Fatal(err)
	}
	kind, payload, _ = other.Next()
	c.Receive(kind, payload)
	m.current.talk = &talk{Conversation: c}
	typeText(m, "never confirmed")
	pressEnter(m)

	m.gotPacket(invitationFrom(t, "luis"))
	m.command("/accept")
	if s := content(m); !strings.Contains(s, "luis may not have received your last message") {
		t.Errorf("it is not on the screen:\n%s", s)
	}
}
