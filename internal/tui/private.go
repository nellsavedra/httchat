package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
	"github.com/nellsavedra/httchat/internal/private"
)

// talk is a private conversation and what is happening to its packets. The
// conversation decides what to send; here it only gets sent, one packet at a time
// so that they do not overtake each other.
type talk struct {
	*private.Conversation
	sending  bool // a packet is on its way to the server
	retrying bool // a retry is scheduled
	reached  bool // the other person has received something
	offline  bool // the other person was not connected the last time
	late     bool // an answer is taking too long
}

// ended is what is left of a conversation that is over, in case the other side has
// not heard.
type ended struct {
	peer      string
	elsewhere bool // it goes on in another of our devices
}

func (t *talk) live() bool { return t != nil && t.State() != private.Closed }

func (m *model) privateWindow(alias string) *window {
	for _, w := range m.windows {
		if w.peer != "" && strings.EqualFold(w.peer, alias) {
			return w
		}
	}
	return nil
}

// invite opens a private conversation, or goes to the one there is.
func (m *model) invite(alias string) tea.Cmd {
	if strings.EqualFold(alias, m.user.Alias) {
		m.problem(m.current, "You cannot open a private conversation with yourself.")
		return nil
	}
	w := m.privateWindow(alias)
	if w == nil {
		w = m.open(newWindow(api.Channel{}, alias))
	}
	m.activate(w)
	if w.invitation != nil {
		return m.accept(w)
	}
	if w.talk.live() {
		return nil
	}
	c, err := private.Invite(m.user.Alias, alias)
	if err != nil {
		m.problem(w, "Error: "+clean(err.Error()))
		return nil
	}
	w.talk = &talk{Conversation: c}
	m.say(w, "Waiting for "+who(alias)+" to accept.")
	return m.push(w.talk)
}

func (m *model) accept(w *window) tea.Cmd {
	t := w.invitation
	w.invitation = nil
	if err := t.Accept(); err != nil {
		m.problem(w, "Error: "+clean(err.Error()))
		return nil
	}
	var cmd tea.Cmd
	if old := w.talk; old.live() {
		cmd = m.end(old) // the new one takes its place
		m.warnLost(w, w, old)
	}
	w.talk = t
	return tea.Batch(cmd, m.push(t))
}

// end closes a conversation from this side.
func (m *model) end(t *talk) tea.Cmd {
	t.Close()
	m.ended[t.ID] = ended{peer: t.Peer}
	m.ending = append(m.ending, t)
	return m.push(t)
}

func (m *model) writePrivate(w *window, text string) tea.Cmd {
	if !w.talk.live() || !w.talk.Write(text) {
		switch {
		case w.invitation != nil:
			m.problem(w, "Not sent: /accept the conversation first.")
		case w.talk.live():
			m.problem(w, "Not sent: "+who(w.peer)+" has not joined the conversation yet.")
		default:
			m.problem(w, "Not sent: there is no conversation. /msg "+clean(w.peer)+" starts a new one.")
		}
		return nil
	}
	m.input.Reset()
	w.show(entry{msg: &api.Message{Alias: m.user.Alias, Text: text, Created: time.Now()}})
	return m.push(w.talk)
}

// push sends the next packet of a conversation, if there is one, and makes sure
// that whatever needs an answer is repeated until it gets one.
func (m *model) push(t *talk) tea.Cmd {
	var cmds []tea.Cmd
	if !t.sending {
		if kind, payload, ok := t.Next(); ok {
			t.sending = true
			cmds = append(cmds, m.send(t, kind, payload))
		}
	}
	if t.Waiting() && !t.retrying {
		t.retrying = true
		cmds = append(cmds, m.later(retryDelay, retryTalkMsg{t}))
	}
	return tea.Batch(cmds...)
}

func (m *model) send(t *talk, kind, payload string) tea.Cmd {
	peer, step := t.Peer, api.PrivateRequest{Conversation: t.ID, Kind: kind, Payload: payload}
	return m.inSession(func() tea.Msg { return packetMsg{t, m.client.SendPrivate(m.ctx, peer, step)} })
}

func (m *model) packetSent(msg packetMsg) tea.Cmd {
	t := msg.talk
	t.sending = false
	t.offline = client.HasCode(msg.err, api.ErrOffline)
	t.reached = t.reached || msg.err == nil
	var refused *client.Error
	if client.HasCode(msg.err, api.ErrUnauthorized) {
		m.failed(msg.err)
		return nil
	}
	if w := m.privateWindow(t.Peer); w != nil && w.talk == t && !t.reached && t.State() == private.Inviting && errors.As(msg.err, &refused) && refused.Status < 500 {
		// Nobody has seen the invitation, so there is nothing to wait for.
		t.Close()
		t.Next() // the farewell, which has no one to go to
		m.ended[t.ID] = ended{peer: t.Peer}
		w.talk = nil
		m.problem(w, "Not started: "+clean(msg.err.Error())+". /msg "+clean(t.Peer)+" tries again, and /leave closes this window.")
		return nil
	}
	cmd := m.push(t)
	if !t.sending {
		m.ending = slices.DeleteFunc(m.ending, func(other *talk) bool { return other == t })
	}
	if len(m.ending) == 0 {
		cmd = tea.Batch(cmd, m.finishClosing())
	}
	return cmd
}

func (m *model) retryTalk(t *talk) tea.Cmd {
	t.retrying = false
	if !t.Waiting() {
		return nil
	}
	t.late = true
	t.Retry()
	return m.push(t)
}

// retryTalks is for when the connection comes back: what was sent in the meantime
// may have been lost.
func (m *model) retryTalks() tea.Cmd {
	var cmds []tea.Cmd
	for _, w := range m.windows {
		if w.talk.live() {
			w.talk.Retry()
			cmds = append(cmds, m.push(w.talk))
		}
	}
	return tea.Batch(cmds...)
}

// closeTalks tells everyone that the private conversations are over and then runs
// another command, without waiting for too long.
func (m *model) closeTalks(then tea.Cmd) tea.Cmd {
	cmds := []tea.Cmd{m.later(closeTimeout, closeTimeoutMsg{})}
	for _, w := range m.windows {
		if w.talk.live() {
			cmds = append(cmds, m.end(w.talk))
		}
	}
	if len(m.ending) == 0 {
		return then
	}
	m.then = then
	return tea.Batch(cmds...)
}

func (m *model) finishClosing() tea.Cmd {
	then := m.then
	m.then = nil
	return then
}

// gotPacket finds the conversation of a packet. The server says who sent it, so
// nobody else can interfere in a conversation even if they know its id.
func (m *model) gotPacket(e api.PrivateEvent) tea.Cmd {
	if over, ok := m.ended[e.Conversation]; ok {
		if over.elsewhere || !strings.EqualFold(over.peer, e.From) || e.Kind != private.Open && e.Kind != private.Accept {
			return nil
		}
		// They are still trying to start it.
		return m.sayGoodbye(e.From, e.Conversation)
	}
	w := m.privateWindow(e.From)
	switch {
	case w != nil && w.talk != nil && w.talk.ID == e.Conversation:
		return m.receive(w, w.talk, e)
	case w != nil && w.invitation != nil && w.invitation.ID == e.Conversation:
		return m.receive(w, w.invitation, e)
	case e.Kind == private.Open:
		return m.invited(w, e)
	}
	return nil // of a conversation on another device, or of one that is over
}

func (m *model) sayGoodbye(alias, id string) tea.Cmd {
	return m.inSession(func() tea.Msg {
		m.client.SendPrivate(m.ctx, alias, api.PrivateRequest{Conversation: id, Kind: private.Close})
		return nil
	})
}

func (m *model) invited(w *window, e api.PrivateEvent) tea.Cmd {
	c, err := private.Invitation(m.user.Alias, e.From, e.Conversation, e.Payload)
	if err != nil {
		return nil
	}
	t := &talk{Conversation: c, reached: true}
	if w == nil {
		w = m.open(newWindow(api.Channel{}, e.From))
	}
	w.peer = e.From // as they write it
	if w.talk.live() && w.talk.State() == private.Inviting {
		// Both at the same time: one of the two invitations has to give way.
		if private.KeepsInvitation(m.user.Alias, e.From) {
			w.talk.Retry() // ours may not have arrived
			return m.push(w.talk)
		}
		w.invitation = t
		return m.accept(w)
	}
	var cmd tea.Cmd
	if w.invitation != nil {
		// From another of their devices, or they started over. Only the last one counts.
		cmd = m.end(w.invitation)
	}
	w.invitation = t
	name := clean(e.From)
	m.say(w, who(name)+" wants to talk in private. /accept or /decline.")
	if w != m.current {
		w.unread++
		m.notice(who(name) + " wants to talk in private. /accept " + name + " or /decline " + name + ".")
	}
	return tea.Batch(cmd, m.bell(w))
}

func (m *model) receive(w *window, t *talk, e api.PrivateEvent) tea.Cmd {
	before := t.State()
	w.peer, t.Peer = e.From, e.From
	text, ok := t.Receive(e.Kind, e.Payload)
	t.late, t.offline = false, false
	if before != private.Talking && t.State() == private.Talking {
		m.showCode(w)
	}
	var bell tea.Cmd
	if ok {
		bell = m.arrived(w, api.Message{Alias: e.From, Text: text, Created: time.Now()})
	}
	if t.State() == private.Closed && before != private.Closed {
		return tea.Batch(bell, m.talkEnded(w, t, before))
	}
	return tea.Batch(bell, m.push(t))
}

func (m *model) showCode(w *window) {
	m.say(w, "Encrypted conversation with "+who(w.peer)+". Verification code: "+privateText.Bold(true).Render(w.talk.Code()))
	m.say(w, "Compare it with "+who(w.peer)+" somewhere else, like a phone call. If it is the same, nobody else can read this, not even the server.")
}

// talkEnded explains why the other side has closed a conversation.
func (m *model) talkEnded(w *window, t *talk, before private.State) tea.Cmd {
	name := who(w.peer)
	m.ended[t.ID] = ended{peer: t.Peer, elsewhere: t.Reason() == private.Elsewhere}
	if t == w.invitation {
		w.invitation = nil
	}
	var cmd tea.Cmd
	switch {
	case t.Reason() == private.Elsewhere:
		m.tell(w, "Answered "+name+" on another of your devices.")
	case before == private.Inviting:
		m.tell(w, name+" declined the conversation.")
		cmd = m.sayGoodbye(t.Peer, t.ID) // so that the invitation goes away on their other devices
	case before == private.Invited:
		m.tell(w, name+" is no longer waiting.")
	default:
		m.say(w, name+" closed the conversation. /leave erases it from this screen.")
		if w != m.current {
			m.notice(name + " closed the private conversation.")
		}
		m.warnLost(w, w, t)
	}
	return cmd
}

// warnLost says in one window what may have been lost in the conversation of another.
func (m *model) warnLost(where, w *window, t *talk) {
	if n := t.Unconfirmed(); n > 0 {
		m.problem(where, who(w.peer)+" may not have received "+plural(n, "your last message", "your last %d messages")+".")
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return fmt.Sprintf(many, n)
}
