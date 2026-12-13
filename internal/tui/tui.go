// Package tui is the terminal interface of httchat.
package tui

import (
	"context"
	"errors"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
	"github.com/nellsavedra/httchat/internal/client"
)

const (
	historySize  = 100
	maxEntries   = 2000 // messages kept in memory, per window
	retryDelay   = 3 * time.Second
	markDelay    = 2 * time.Second // between telling the server what has been read
	closeTimeout = 2 * time.Second // to say goodbye in private conversations when quitting
)

// Tokens keeps the session between runs.
type Tokens interface {
	Load() (string, error)
	Save(token string) error
	Delete() error
}

// Options is what the interface needs from outside.
type Options struct {
	Server     string                    // the one to start with; empty to ask for it
	SaveServer func(server string) error // remembers the one the user connects to
	Tokens     func(server string) Tokens
	Device     string
}

// Run opens the interface and does not return until the user quits.
func Run(ctx context.Context, opts Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := tea.NewProgram(newModel(ctx, opts), tea.WithContext(ctx)).Run()
	return err
}

type screen int

const (
	screenServer screen = iota
	screenStart         // checking the server and the saved session
	screenEmail
	screenCode
	screenAlias
	screenChat
)

type model struct {
	ctx  context.Context
	opts Options
	// These two never change, so that nothing meant for a server can reach another
	// one: connecting to another server takes a new model. They are nil until there
	// is a server.
	client *client.Client
	tokens Tokens
	next   *model // the one that takes over; see switchTo

	screen screen
	width  int
	height int
	input  textinput.Model
	busy   bool   // a request of the login screens is in flight, so Enter waits
	info   string // notice on the login screens
	err    string
	email  string
	// The terminal is in the background. Not all of them tell.
	blurred bool

	chat
	session int // changes on leaving; see inSession
}

// chat is everything that is forgotten when the session ends.
type chat struct {
	user       api.User
	windows    []*window
	home       *window // shown while there are no other windows
	current    *window
	wanted     string // channel to switch to as soon as it appears
	connected  bool
	listed     bool   // the channels have arrived at least once
	welcomed   bool   // the first notice has been shown
	warning    string // shown under the history, where it can be seen
	requests   []api.AdmissionRequest
	stopFollow context.CancelFunc
	completion completion

	ended  map[string]ended // conversations that are over, by id
	ending []*talk          // closed, but the other side has not been told yet
	then   tea.Cmd          // what to do after that: quit or log out
}

func newModel(ctx context.Context, opts Options) *model {
	m := &model{ctx: ctx, opts: opts, width: 80, height: 24}
	m.input = textinput.New()
	m.input.SetVirtualCursor(false)
	styles := m.input.Styles()
	styles.Focused.Prompt, styles.Blurred.Prompt = plain, plain // the prompt has its own colors
	m.input.SetStyles(styles)
	m.input.Focus()
	m.reset()
	m.show(screenServer)
	if opts.Server == "" {
		return m
	}
	c, err := client.New(opts.Server)
	if err != nil {
		m.err = clean(err.Error())
		m.input.SetValue(opts.Server)
		return m
	}
	m.client, m.tokens = c, opts.Tokens(c.Server())
	m.show(screenStart)
	return m
}

// reset forgets everything about the session, private conversations included.
func (m *model) reset() {
	if m.stopFollow != nil {
		m.stopFollow()
	}
	m.session++
	m.chat = chat{home: newWindow(api.Channel{}, ""), ended: map[string]ended{}}
	m.current = m.home
	m.resize()
}

// Internal messages: the result of each request.
type (
	checkedMsg struct {
		client *client.Client
		err    error
	}
	switchMsg struct {
		server  string
		saveErr error
	}
	startedMsg struct {
		token string
		user  api.User
		err   error
	}
	retryStartMsg struct{}
	codeSentMsg   struct{ err error }
	loggedInMsg   struct {
		user    api.User
		err     error
		saveErr error
	}
	aliasSetMsg struct {
		user api.User
		err  error
	}
	// sessionMsg wraps the ones below; see inSession.
	sessionMsg struct {
		session int
		msg     tea.Msg
	}
	followMsg struct {
		event  client.Event
		events <-chan client.Event
	}
	historyMsg struct {
		window *window
		visit  int
		list   []api.Message
		err    error
	}
	retryHistoryMsg struct {
		window *window
		visit  int
	}
	sentMsg struct {
		window *window
		text   string
		id     int64
		err    error
	}
	// answerMsg is the result of a command: notices to show, or an error.
	answerMsg struct {
		notices []string
		err     error
	}
	leftMsg struct {
		window *window
		err    error
	}
	markedMsg struct {
		window *window
		id     int64
		err    error
	}
	markAgainMsg struct{ window *window }
	loggedOutMsg struct{ err error }
	packetMsg    struct {
		talk *talk
		err  error
	}
	retryTalkMsg    struct{ talk *talk }
	closeTimeoutMsg struct{}
)

// inSession ties the result of a request to the current session. If the user
// leaves it before the result arrives, the result is dropped: it could otherwise
// log out the next session.
func (m *model) inSession(cmd tea.Cmd) tea.Cmd {
	session := m.session
	return func() tea.Msg { return sessionMsg{session, cmd()} }
}

// later delivers a message after a while, if the session is still the same.
func (m *model) later(delay time.Duration, msg tea.Msg) tea.Cmd {
	return m.inSession(tea.Tick(delay, func(time.Time) tea.Msg { return msg }))
}

func (m *model) Init() tea.Cmd {
	if m.screen != screenStart {
		return nil
	}
	return m.check(m.client)
}

// check asks a server whether it is an httchat one that this client understands.
func (m *model) check(c *client.Client) tea.Cmd {
	return m.inSession(func() tea.Msg { return checkedMsg{c, c.Check(m.ctx)} })
}

// connect goes to another server if it passes the check. Until then, the user stays
// where they are.
func (m *model) connect(address string) tea.Cmd {
	c, err := client.New(address)
	if err != nil {
		m.notConnected(err)
		return nil
	}
	if m.screen == screenChat {
		if c.Server() == m.client.Server() {
			m.notice("You are already on " + clean(c.Server()) + ".")
			return nil
		}
		m.notice("Connecting to " + clean(c.Server()) + "…")
	} else {
		m.info = "Connecting to " + clean(c.Server()) + "…"
	}
	m.busy = true
	return m.check(c)
}

func (m *model) notConnected(err error) {
	if m.screen == screenChat {
		m.problem(m.current, "Error: "+clean(err.Error())+". You are still on "+clean(m.client.Server())+".")
		return
	}
	m.info, m.err = "", clean(err.Error())
}

func (m *model) checked(msg checkedMsg) tea.Cmd {
	var incompatible *client.Incompatible
	switch {
	case m.then != nil: // quitting
		return nil
	case m.screen != screenStart && msg.err == nil:
		// Still busy: what is being typed must not go anywhere.
		return m.closeTalks(m.inSession(func() tea.Msg {
			server := msg.client.Server()
			return switchMsg{server, m.opts.SaveServer(server)}
		}))
	case m.screen != screenStart:
		m.busy = false
		m.notConnected(msg.err)
		return nil
	case errors.As(msg.err, &incompatible):
		m.askServer()
		m.err = clean(msg.err.Error())
		return nil
	case msg.err != nil:
		m.err = clean(msg.err.Error()) + ". Retrying…"
		return m.later(retryDelay, retryStartMsg{})
	}
	return m.inSession(m.start)
}

// switchTo starts over on another server. What is still in flight belongs to this
// model, which nobody uses from now on.
func (m *model) switchTo(msg switchMsg) tea.Cmd {
	m.reset()
	opts := m.opts
	opts.Server = msg.server
	n := newModel(m.ctx, opts)
	n.session = m.session + 1
	n.width, n.height, n.blurred = m.width, m.height, m.blurred
	n.resize()
	if msg.saveErr != nil {
		n.warning = "The server could not be saved, so you will have to type it again next time."
	}
	m.next = n
	return n.Init()
}

// askServer goes to the screen that asks for a server, forgetting what was in flight.
func (m *model) askServer() {
	m.session++
	m.show(screenServer)
	m.input.SetValue(m.client.Server())
}

// start logs in with the saved session, if there is one.
func (m *model) start() tea.Msg {
	token, err := m.tokens.Load()
	if err != nil || token == "" {
		return startedMsg{err: err}
	}
	m.client.SetToken(token)
	u, err := m.client.Me(m.ctx)
	return startedMsg{token: token, user: u, err: err}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	if m.next != nil {
		return m.next, cmd
	}
	return m, tea.Batch(cmd, m.markRead())
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resize()
		return nil
	case tea.FocusMsg:
		m.blurred = false
		return nil
	case tea.BlurMsg:
		m.blurred = true
		return nil
	case tea.KeyPressMsg:
		if cmd, done := m.key(msg); done {
			return cmd
		}

	case checkedMsg:
		return m.checked(msg)
	case switchMsg:
		return m.switchTo(msg)
	case startedMsg:
		return m.started(msg)
	case retryStartMsg:
		return m.check(m.client)
	case codeSentMsg:
		m.busy = false
		if msg.err != nil {
			m.err = clean(msg.err.Error())
			return nil
		}
		m.show(screenCode)
		m.info = "If you have access, a 6-digit code is on its way to " + clean(m.email) + ". If not, it will arrive when the admin accepts you. It is valid for 10 minutes."
		return nil
	case loggedInMsg:
		m.busy = false
		if msg.err != nil {
			m.err = clean(msg.err.Error())
			m.input.Reset()
			return nil
		}
		if msg.saveErr != nil {
			m.warning = "The session could not be saved to the keychain, so you will have to log in again next time."
		}
		return m.enter(msg.user)
	case aliasSetMsg:
		if client.HasCode(msg.err, api.ErrAliasAlreadySet) {
			// Picked in another terminal while this one was asking for it.
			return func() tea.Msg {
				u, err := m.client.Me(m.ctx)
				return aliasSetMsg{u, err}
			}
		}
		m.busy = false
		if msg.err != nil {
			m.failed(msg.err)
			return nil
		}
		return m.enter(msg.user)

	case sessionMsg:
		if msg.session != m.session || msg.msg == nil {
			return nil
		}
		return m.update(msg.msg)
	case followMsg:
		return m.followed(msg)
	case historyMsg:
		return m.gotHistory(msg)
	case retryHistoryMsg:
		if msg.visit != msg.window.visit {
			return nil
		}
		return m.loadHistory(msg.window)
	case sentMsg:
		m.sent(msg)
		return nil
	case answerMsg:
		if msg.err != nil {
			m.wanted = ""
			m.failed(msg.err)
			return nil
		}
		for _, text := range msg.notices {
			m.notice(text)
		}
		return nil
	case leftMsg:
		if msg.err != nil {
			msg.window.leaving = false
			m.failed(msg.err)
		}
		return nil // the window goes away when the new list of channels arrives
	case markedMsg:
		return m.gotMarked(msg)
	case markAgainMsg:
		msg.window.marking = false
		return nil
	case loggedOutMsg:
		m.busy = false
		if msg.err != nil && !client.HasCode(msg.err, api.ErrUnauthorized) {
			m.problem(m.current, "Could not log out: "+clean(msg.err.Error()))
			return nil
		}
		m.leave("Logged out.")
		return nil
	case packetMsg:
		return m.packetSent(msg)
	case retryTalkMsg:
		return m.retryTalk(msg.talk)
	case closeTimeoutMsg:
		return m.finishClosing()
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return cmd
}

// key handles the keys that are not for typing.
func (m *model) key(msg tea.KeyPressMsg) (cmd tea.Cmd, done bool) {
	switch msg.String() {
	case "ctrl+c":
		if m.then != nil { // the second time it does not wait
			return tea.Quit, true
		}
		return m.closeTalks(tea.Quit), true
	case "enter":
		if m.busy || m.then != nil || m.screen == screenStart {
			return nil, true
		}
		return m.submit(strings.TrimSpace(m.input.Value())), true
	case "esc":
		switch {
		case m.busy:
		case m.screen == screenCode:
			m.show(screenEmail)
			m.input.SetValue(m.email)
		case m.screen == screenEmail || m.screen == screenStart:
			m.askServer()
		}
		return nil, true
	}
	if m.screen != screenChat {
		return nil, false
	}
	w := m.current
	// The arrows also cover the mouse wheel: many terminals turn it into arrow
	// keys in full-screen programs.
	switch key := msg.String(); key {
	case "tab":
		if !m.complete() {
			m.step(1)
		}
		return nil, true
	case "shift+tab":
		m.step(-1)
		return nil, true
	case "alt+1", "alt+2", "alt+3", "alt+4", "alt+5", "alt+6", "alt+7", "alt+8", "alt+9":
		if i := int(key[4] - '1'); i < len(m.windows) {
			m.activate(m.windows[i])
		}
		return nil, true
	case "ctrl+p":
		m.recall(-1)
		return nil, true
	case "ctrl+n":
		m.recall(1)
		return nil, true
	case "up":
		w.view.ScrollUp(1)
	case "down":
		w.view.ScrollDown(1)
	case "pgup":
		w.view.PageUp()
	case "pgdown":
		w.view.PageDown()
	default:
		return nil, false
	}
	if w.view.AtBottom() {
		w.unseen = false
	}
	return nil, true
}

func (m *model) submit(text string) tea.Cmd {
	if text == "" {
		return nil
	}
	m.err = ""
	switch m.screen {
	case screenServer:
		return m.connect(text)
	case screenEmail:
		m.email, m.busy = text, true
		return func() tea.Msg { return codeSentMsg{m.client.RequestCode(m.ctx, text)} }
	case screenCode:
		m.busy = true
		email := m.email
		return func() tea.Msg {
			res, err := m.client.Login(m.ctx, email, text, m.opts.Device)
			if err != nil {
				return loggedInMsg{err: err}
			}
			return loggedInMsg{user: res.User, saveErr: m.tokens.Save(res.Token)}
		}
	case screenAlias:
		m.busy = true
		return func() tea.Msg {
			u, err := m.client.SetAlias(m.ctx, text)
			return aliasSetMsg{u, err}
		}
	}
	// To see the answer, and what others have said in the meantime.
	m.current.view.GotoBottom()
	m.current.unseen = false
	m.current.remember(text)
	if command, ok := strings.CutPrefix(text, "/"); !ok || strings.HasPrefix(command, "/") {
		return m.write(text)
	}
	if action, ok := strings.CutPrefix(text, actionPrefix); ok && strings.TrimSpace(action) != "" {
		return m.write("/" + actionPrefix + strings.TrimSpace(action)) // write takes one slash away
	}
	m.input.Reset()
	return m.command(text)
}

func (m *model) started(msg startedMsg) tea.Cmd {
	switch {
	case msg.token == "":
		m.show(screenEmail)
		if msg.err != nil {
			m.info = "Could not read the keychain: " + clean(msg.err.Error())
		}
		return nil
	case client.HasCode(msg.err, api.ErrUnauthorized):
		m.leave("Your saved session is no longer valid.")
		return nil
	case msg.err != nil:
		m.err = clean(msg.err.Error()) + ". Retrying…"
		return m.later(retryDelay, retryStartMsg{})
	}
	return m.enter(msg.user)
}

// enter goes to the chat, or to picking an alias if there is none yet.
func (m *model) enter(u api.User) tea.Cmd {
	m.user = u
	if u.Alias == "" {
		m.show(screenAlias)
		return nil
	}
	m.show(screenChat)

	ctx, cancel := context.WithCancel(m.ctx)
	m.stopFollow = cancel
	events := make(chan client.Event)
	go func() {
		defer close(events)
		m.client.Follow(ctx, func(e client.Event) {
			select {
			case events <- e:
			case <-ctx.Done():
			}
		})
	}()
	return m.nextEvent(events)
}

// leave forgets the session and goes back to the login screen.
func (m *model) leave(reason string) {
	m.reset()
	m.client.SetToken("")
	m.show(screenEmail)
	m.info = reason
	if err := m.tokens.Delete(); err != nil {
		m.info += " It could not be removed from the keychain: " + clean(err.Error())
	}
}

func (m *model) show(s screen) {
	m.screen = s
	m.info, m.err, m.busy = "", "", false
	m.input.Reset()
	m.input.CharLimit = 0
	if s == screenChat {
		m.input.CharLimit = api.MaxMessageRunes
	}
	m.input.Prompt = m.prompt()
	m.resize()
}

// failed shows an error, or goes back to login if the session is no longer valid.
func (m *model) failed(err error) {
	switch {
	case client.HasCode(err, api.ErrUnauthorized):
		m.leave("Your session was closed. Log in again.")
	case m.screen == screenChat:
		m.problem(m.current, "Error: "+clean(err.Error()))
	default:
		m.err = clean(err.Error())
	}
}

func (m *model) nextEvent(events <-chan client.Event) tea.Cmd {
	return m.inSession(func() tea.Msg {
		e, ok := <-events
		if !ok {
			return nil
		}
		return followMsg{e, events}
	})
}

func (m *model) followed(msg followMsg) tea.Cmd {
	var cmd tea.Cmd
	switch e := msg.event.(type) {
	case client.Disconnected:
		m.connected = false
	case client.Channels:
		cmd = m.gotChannels(e)
	case client.NewMessage:
		cmd = m.gotMessage(e.Message)
	case client.Requests:
		m.gotRequests(e)
	case client.Private:
		cmd = m.gotPacket(e.PrivateEvent)
	case client.SessionClosed:
		m.leave("Your session was closed. Log in again.")
		return nil
	}
	return tea.Batch(cmd, m.nextEvent(msg.events))
}
