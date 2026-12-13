package tui

import (
	"errors"
	"slices"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
)

// window is a channel or a private conversation. Only one is on screen at a time.
// The text being typed belongs to the window, so that something private cannot end
// up in a channel.
type window struct {
	channel api.Channel
	peer    string // alias of the other person; empty in channels
	self    string // alias of the user, to see what names them

	entries []entry
	lines   []string // entries, wrapped to the terminal width
	lastDay string
	width   int
	view    viewport.Model
	unseen  bool // messages arrived while scrolled up
	draft   string
	typed   []string // what the user has sent from here; see remember
	recall  int      // which of those is in the input, or len(typed) for none
	typing  string   // what was in the input before going through typed

	// Channels only. What is unread follows from channel.LastRead; see unreadCount.
	lastID  int64          // newest message here
	visit   int            // changes on coming back, so that a history from before is not used
	loaded  bool           // the history has arrived
	deleted map[int64]bool // messages deleted before that
	marked  int64          // last read message that the server knows about
	marking bool           // it is being told, or it has just been, so the next time has to wait
	sentID  int64          // last message sent from here, which may still be on its way back
	sending bool
	leaving bool // asked to leave
	gone    bool // no longer a member: it can only be read

	// Private conversations only. unread are the messages that arrived while looking
	// at another window, which no one else keeps count of. invitation is one that the
	// other person has started and is still unanswered, even if there was another one
	// before.
	unread           int
	talk, invitation *talk
}

// entry is a message or, if msg is nil, a notice from the TUI itself, already
// styled: see info and problem.
type entry struct {
	msg    *api.Message
	notice string
	margin string
}

func newWindow(channel api.Channel, peer string) *window {
	return &window{channel: channel, peer: peer, marked: channel.LastRead, view: viewport.New()}
}

func (w *window) title() string {
	switch {
	case w.peer != "":
		return "@" + clean(w.peer)
	case w.channel.Name != "":
		return "#" + clean(w.channel.Name)
	}
	return "httchat"
}

// open adds a window at the end, without going to it.
func (m *model) open(w *window) *window {
	w.self = m.user.Alias
	w.resize(m.width, m.height)
	m.windows = append(m.windows, w)
	if m.current == m.home {
		// There was nothing to look at, and what was being typed had no destination.
		m.current = w
	}
	return w
}

// activate changes the window on screen. Only call it when the user asks for it:
// if it changed by itself, what they are typing would go to another place.
func (m *model) activate(w *window) {
	if w == m.current {
		return
	}
	m.current.draft = m.input.Value()
	m.look(w)
}

func (m *model) look(w *window) {
	m.current, m.completion = w, completion{}
	m.input.SetValue(w.draft)
	m.input.CursorEnd()
	m.input.Prompt = m.prompt()
	w.draft, w.unread = "", 0
}

func (m *model) step(by int) {
	if n := len(m.windows); n > 0 {
		i := slices.Index(m.windows, m.current)
		m.activate(m.windows[(i+by+n)%n])
	}
}

func (m *model) remove(w *window) {
	i := slices.Index(m.windows, w)
	if i < 0 {
		return
	}
	m.windows = slices.Delete(m.windows, i, i+1)
	switch {
	case w != m.current:
	case len(m.windows) == 0:
		m.look(m.home)
		m.notice("You have no channels open. Type /channels to see the public ones.")
	default:
		m.look(m.windows[max(i-1, 0)])
	}
}

func (m *model) channelWindow(name string) *window {
	for _, w := range m.windows {
		if w.peer == "" && strings.EqualFold(w.channel.Name, name) {
			return w
		}
	}
	return nil
}

func (m *model) gotChannels(list []api.Channel) tea.Cmd {
	var cmds []tea.Cmd
	if !m.connected {
		m.connected = true
		cmds = append(cmds, m.retryTalks())
	}
	for _, channel := range list {
		w := m.channelWindow(channel.Name)
		if w != nil && !w.gone {
			w.marked = max(w.marked, channel.LastRead)
			w.channel.LastRead = max(w.channel.LastRead, channel.LastRead) // read on another device
			continue
		}
		if w == nil {
			w = m.open(newWindow(channel, ""))
		} else {
			// Back in: start over, because there can be a gap in the messages.
			old := *w
			*w = *newWindow(channel, "")
			w.draft, w.visit, w.self = old.draft, old.visit+1, old.self
			w.typed, w.recall = old.typed, len(old.typed)
			w.resize(m.width, m.height)
		}
		cmds = append(cmds, m.loadHistory(w))
		if !m.listed {
			continue
		}
		if channel.Owner == m.user.Alias {
			m.say(w, "This channel is yours. /invite <alias> adds people and /kick <alias> removes them.")
		}
		switch {
		case w == m.current:
		case strings.EqualFold(m.wanted, channel.Name) && m.input.Value() == "":
			m.activate(w)
		default:
			m.notice("You are now in " + w.title() + ". Tab changes window.")
		}
	}
	listed := func(name string) bool {
		return slices.ContainsFunc(list, func(c api.Channel) bool { return strings.EqualFold(c.Name, name) })
	}
	for _, w := range slices.Clone(m.windows) {
		if w.peer != "" || w.gone || listed(w.channel.Name) {
			continue
		}
		if w.leaving && (w != m.current || m.input.Value() == "") {
			m.remove(w)
			continue
		}
		w.gone = true
		m.tell(w, "You are no longer in "+w.title()+". /leave closes its window.")
	}
	m.listed = true
	if listed(m.wanted) { // the list also arrives for other reasons
		m.wanted = ""
	}
	return tea.Batch(cmds...)
}

func (m *model) loadHistory(w *window) tea.Cmd {
	name, visit := w.channel.Name, w.visit
	return m.inSession(func() tea.Msg {
		list, err := m.client.History(m.ctx, name, historySize)
		return historyMsg{w, visit, list, err}
	})
}

func (m *model) gotHistory(msg historyMsg) tea.Cmd {
	w := msg.window
	if msg.visit != w.visit {
		return nil // it may have messages that have been deleted since
	}
	var refused *client.Error
	switch {
	case msg.err == nil:
	case client.HasCode(msg.err, api.ErrUnauthorized):
		m.failed(msg.err)
		return nil
	case errors.As(msg.err, &refused) && refused.Status < 500:
		m.problem(w, "Error: "+clean(msg.err.Error())) // removed from the channel in the meantime
	default:
		return m.later(retryDelay, retryHistoryMsg{w, w.visit})
	}
	// Messages may have arrived through the stream while this was loading.
	newer := w.entries
	w.entries, w.lines, w.lastDay = nil, nil, ""
	var last int64
	fresh := 0
	for _, v := range msg.list {
		last = v.ID
		if w.deleted[v.ID] {
			continue
		}
		if m.isUnread(w, &v) {
			if fresh++; fresh == 1 {
				w.add(info("New since the last time:"))
			}
		}
		w.add(entry{msg: &v})
	}
	w.loaded, w.deleted = true, nil
	w.lastID = max(w.lastID, last)
	for _, e := range newer {
		if e.msg == nil || e.msg.ID > last {
			w.add(e)
		}
	}
	w.refresh(true)
	if !m.welcomed && w == m.current {
		m.welcomed = true
		news := ""
		if fresh > 0 {
			news = " There are " + atMost99(fresh) + " new messages."
			if fresh == 1 {
				news = " There is 1 new message."
			}
		}
		m.notice("You are in " + w.title() + "." + news + " Type /help to see the commands.")
		if m.warning != "" {
			m.problem(m.current, m.warning)
			m.warning = ""
		}
	}
	return nil
}

func (m *model) gotMessage(msg api.Message) tea.Cmd {
	w := m.channelWindow(msg.Channel)
	if w == nil || msg.ID <= w.lastID {
		return nil // already here, or it will come with the history of the channel
	}
	w.lastID = msg.ID
	if msg.Deletes != 0 {
		w.erase(msg.Deletes, msg.Alias)
		return nil
	}
	return m.arrived(w, msg)
}

// erase puts a notice in the place of a message that someone has deleted.
func (w *window) erase(id int64, by string) {
	if !w.loaded {
		// The history that is on its way may still have it.
		if w.deleted == nil {
			w.deleted = map[int64]bool{}
		}
		w.deleted[id] = true
	}
	i := slices.IndexFunc(w.entries, func(e entry) bool { return e.msg != nil && e.msg.ID == id })
	if i < 0 {
		return
	}
	notice := who(by) + " deleted a message"
	if author := w.entries[i].msg.Alias; author != by {
		notice += " from " + who(author)
	}
	w.entries[i] = info(notice + ".")
	bottom := w.view.AtBottom()
	w.relayout()
	w.refresh(bottom)
}

// arrived shows a new message, and rings if it is for the user.
func (m *model) arrived(w *window, msg api.Message) tea.Cmd {
	w.show(entry{msg: &msg})
	if w.peer != "" {
		if w != m.current {
			w.unread++
		}
		return m.bell(w)
	}
	if m.isUnread(w, &msg) && mentionsMe(&msg, m.user.Alias) {
		return m.bell(w)
	}
	return nil
}

func (m *model) isUnread(w *window, msg *api.Message) bool {
	return msg.ID > w.channel.LastRead && msg.Alias != m.user.Alias
}

func (m *model) unreadCount(w *window) int {
	if w.peer != "" {
		return w.unread
	}
	n := 0
	for _, e := range slices.Backward(w.entries) {
		if e.msg == nil {
			continue
		}
		if e.msg.ID <= w.channel.LastRead {
			break
		}
		if m.isUnread(w, e.msg) {
			n++
		}
	}
	return n
}

// markRead notes what the user has in front of them as read, and tells the server.
// It runs after every update, so nothing else has to remember to do it.
func (m *model) markRead() tea.Cmd {
	if w := m.current; w.loaded && !m.blurred && w.view.AtBottom() {
		w.channel.LastRead = max(w.channel.LastRead, w.lastID)
	}
	var cmds []tea.Cmd
	for _, w := range m.windows {
		id := w.channel.LastRead
		if id <= w.marked || w.marking || w.gone || !m.connected {
			continue
		}
		w.marking = true
		cmds = append(cmds, m.inSession(func() tea.Msg {
			return markedMsg{w, id, m.client.MarkRead(m.ctx, w.channel.Name, id)}
		}))
	}
	return tea.Batch(cmds...)
}

func (m *model) gotMarked(msg markedMsg) tea.Cmd {
	var refused *client.Error
	switch {
	case client.HasCode(msg.err, api.ErrUnauthorized):
		m.failed(msg.err)
		return nil
	case msg.err == nil, errors.As(msg.err, &refused) && refused.Status < 500:
		msg.window.marked = max(msg.window.marked, msg.id)
	}
	// Otherwise it did not arrive, and markRead tries again after the same time.
	return m.later(markDelay, markAgainMsg{msg.window})
}

// write sends what the user has typed to the window on screen. If there is nobody
// to send it to, it stays in the input.
func (m *model) write(text string) tea.Cmd {
	text = strings.TrimPrefix(text, "/") // "//" is for messages that start with a slash
	w := m.current
	switch {
	case w == m.home:
		m.notice("This is not a channel. Type /channels to see the public ones.")
		return nil
	case w.peer != "":
		return m.writePrivate(w, text)
	case w.gone:
		m.problem(w, "Not sent: you are no longer in "+w.title()+".")
		return nil
	case w.sending: // one at a time, so they arrive in the order they were written
		return nil
	}
	w.sending = true
	m.input.Reset()
	return m.inSession(func() tea.Msg {
		id, err := m.client.Send(m.ctx, w.channel.Name, text)
		return sentMsg{w, text, id, err}
	})
}

// sent does not draw the message: it arrives through the stream, like all others
// and in the same order for everyone.
func (m *model) sent(msg sentMsg) {
	w := msg.window
	w.sending = false
	if msg.err == nil {
		w.sentID = msg.id
		return
	}
	text := msg.text
	if strings.HasPrefix(text, "/") {
		text = "/" + text
	}
	switch {
	case w == m.current && m.input.Value() == "":
		m.input.SetValue(text)
		m.input.CursorEnd()
	case w != m.current && w.draft == "":
		w.draft = text
	default:
		m.problem(w, "Not sent: "+clean(msg.text))
	}
	if client.HasCode(msg.err, api.ErrUnauthorized) {
		m.failed(msg.err)
		return
	}
	m.problem(w, "Error: "+clean(msg.err.Error()))
	if w != m.current {
		m.problem(m.current, "A message to "+w.title()+" could not be sent.")
	}
}
