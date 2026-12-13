package tui

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
)

// help fits in 80 columns, so that it does not scroll away.
const help = `/channels, /who    the channels you can join; who is in this one
/join, /leave      join a channel; leave it, or close a private window
/create <name>     new public channel; add "private" for a private one
/invite, /kick     add or remove someone by alias, if the channel is yours
/ban, /unban       remove someone for good, or let them join again
/delete [alias]    your last message, or theirs if the channel is yours
/msg <alias>       talk in private: encrypted and never stored
/me <text>         say what you are doing, as * alias <text>
/accept, /decline  answer someone who wants to talk in private
/code              verification code of this private conversation
/sessions          where you are logged in; /close <n> closes one of those
/connect <server>  go to another httchat server; you stay logged in here
/logout, /quit     close this session; quit and stay logged in (or Ctrl+C)
/clear             empty this window; the messages stay in the channel
Tab                complete an alias, #channel or command, or next window
Shift+Tab, Alt+1   previous window; first window, and so on up to Alt+9
Ctrl+P, Ctrl+N     what you sent before; PgUp, PgDn and the arrows scroll`

// Only the admin sees this part.
const adminHelp = `/requests          who is waiting to be let in
/accept <email>    let someone in; /decline <email> takes access away
/block, /unblock   the same by alias, for someone who has already been in
/kick, /ban and /delete also work in channels that are not yours`

func (m *model) command(text string) tea.Cmd {
	fields := strings.Fields(text)
	name, args := fields[0], fields[1:]
	if irc, ok := ircNames[name]; ok {
		name = irc
	}
	arg := ""
	if len(args) > 0 {
		// People write channels and aliases the way they see them.
		arg = strings.TrimLeft(args[0], "#@")
	}
	w := m.current
	usage := func(text string) tea.Cmd {
		m.notice("Usage: " + text)
		return nil
	}

	switch name {
	case "/help":
		lines := helpLines(help, actionText)
		if m.user.Admin {
			admin := helpLines(adminHelp, yellowText)
			admin[0].margin = yellowText.Render("admin ")
			lines = append(lines, admin...)
		}
		for _, e := range lines {
			w.show(e)
		}

	case "/channels":
		return m.ask(func(ctx context.Context) ([]string, error) {
			list, err := m.client.Channels(ctx)
			return describeChannels(list), err
		})
	case "/join":
		if arg == "" || len(args) > 1 {
			return usage("/join <name>")
		}
		arg = strings.ToLower(arg)
		if w := m.channelWindow(arg); w != nil && !w.gone {
			m.activate(w)
			return nil
		}
		m.wanted = arg
		return m.ask(func(ctx context.Context) ([]string, error) { return nil, m.client.JoinChannel(ctx, arg) })
	case "/create":
		private := len(args) == 2 && args[1] == "private"
		if arg == "" || len(args) > 1 && !private {
			return usage("/create <name> or /create <name> private")
		}
		arg = strings.ToLower(arg)
		m.wanted = arg
		return m.ask(func(ctx context.Context) ([]string, error) { return nil, m.client.CreateChannel(ctx, arg, private) })
	case "/leave":
		return m.leaveWindow(w)
	case "/me": // with text, it is a message; see submit
		return usage("/me <text>, for example /me is back")
	case "/clear":
		w.entries, w.lines, w.lastDay = nil, nil, ""
		w.refresh(true)

	case "/delete":
		words := ""
		if len(args) > 1 {
			words = wordsOf(strings.Join(args[1:], " "))
		}
		if len(args) > 0 && arg == "" || len(args) > 1 && words == "" {
			return usage("/delete for your last message, or /delete <alias> [some words from it]")
		}
		return m.delete(w, arg, words)
	case "/block", "/unblock":
		if arg == "" || len(args) > 1 {
			return usage(name + " <alias>")
		}
		block, result := name == "/block", who(arg)+" can log in again."
		if block {
			result = who(arg) + " is blocked: their sessions are closed and they cannot log in."
		}
		return m.ask(func(ctx context.Context) ([]string, error) {
			return []string{result}, m.client.Block(ctx, arg, block)
		})

	case "/who", "/invite", "/kick", "/ban", "/unban":
		if w.channel.Name == "" {
			m.problem(w, "That only works in a channel.")
			return nil
		}
		if name != "/who" && (arg == "" || len(args) > 1) {
			return usage(name + " <alias>")
		}
		channel, title, alias := w.channel.Name, w.title(), who(arg)
		return m.ask(func(ctx context.Context) ([]string, error) {
			switch name {
			case "/invite":
				return []string{alias + " is now in " + title + "."}, m.client.AddMember(ctx, channel, arg)
			case "/kick":
				return []string{alias + " is no longer in " + title + "."}, m.client.RemoveMember(ctx, channel, arg)
			case "/ban":
				return []string{alias + " is banned from " + title + "."}, m.client.Ban(ctx, channel, arg)
			case "/unban":
				return []string{alias + " is not banned from " + title + "."}, m.client.Unban(ctx, channel, arg)
			}
			list, err := m.client.Members(ctx, channel)
			return []string{title + ": " + describeMembers(list)}, err
		})

	case "/msg":
		if arg == "" || len(args) > 1 {
			return usage("/msg <alias>, and then write in its window")
		}
		return m.invite(arg)
	case "/requests":
		m.showRequests()
	case "/accept", "/decline":
		if strings.Contains(arg, "@") { // an email, because aliases cannot have one
			return m.admit(arg, name == "/accept")
		}
		w := m.invitationFor(arg)
		if w == nil {
			m.problem(m.current, "There is no invitation to answer.")
			return nil
		}
		if name == "/accept" {
			m.activate(w)
			return m.accept(w)
		}
		cmd := m.end(w.invitation)
		w.invitation = nil
		if w.talk == nil {
			m.remove(w)
		}
		m.notice("You declined the conversation with " + who(w.peer) + ".")
		return cmd
	case "/code":
		if !w.talk.live() || w.talk.Code() == "" {
			m.problem(w, "That only works in an open private conversation.")
			return nil
		}
		m.showCode(w)

	case "/sessions":
		return m.ask(func(ctx context.Context) ([]string, error) {
			list, err := m.client.Sessions(ctx)
			return describeSessions(list), err
		})
	case "/close":
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil {
			return usage("/close <n>. Run /sessions to see the numbers.")
		}
		return m.ask(func(ctx context.Context) ([]string, error) {
			return []string{fmt.Sprintf("Session %d closed.", id)}, m.client.CloseSession(ctx, id)
		})
	case "/connect":
		if len(args) != 1 {
			return usage("/connect <server>. You are on " + clean(m.client.Server()) + ".")
		}
		return m.connect(args[0])
	case "/logout":
		m.busy = true
		return m.closeTalks(m.inSession(func() tea.Msg { return loggedOutMsg{m.client.Logout(m.ctx)} }))
	case "/quit":
		return m.closeTalks(tea.Quit)
	default:
		m.problem(w, "There is no "+clean(name)+" command. Type /help to see them all, or start with // to send it as a message.")
	}
	return nil
}

// delete looks for the message among those in the window: the last one of someone,
// the user if there is no alias, that has some words. There is no way back, so when
// in doubt it deletes nothing.
func (m *model) delete(w *window, alias, words string) tea.Cmd {
	if w.channel.Name == "" {
		m.problem(w, "That only works in a channel.")
		return nil
	}
	whose := who(alias)
	if alias == "" {
		alias, whose = m.user.Alias, "you"
	}
	if strings.EqualFold(alias, m.user.Alias) && (w.sending || w.sentID > w.lastID) {
		m.notice("Your last message is still on its way. Try again in a moment.")
		return nil
	}
	for _, e := range slices.Backward(w.entries) {
		// What has arrived below while scrolled up cannot be what they mean.
		seen := e.msg != nil && e.msg.ID <= w.channel.LastRead
		if !seen || !strings.EqualFold(e.msg.Alias, alias) || !strings.Contains(wordsOf(e.msg.Text), words) {
			continue
		}
		channel, id := w.channel.Name, e.msg.ID
		return m.ask(func(ctx context.Context) ([]string, error) { return nil, m.client.Delete(ctx, channel, id) })
	}
	if words != "" {
		whose += " with those words"
	}
	m.problem(w, "There is no message from "+whose+" here.")
	return nil
}

// wordsOf makes texts easy to compare by whole words: without capitals, and without
// punctuation around them. There is a space before and after each one.
func wordsOf(text string) string {
	var all []string
	for _, word := range strings.Fields(strings.ToLower(clean(text))) {
		if word = strings.TrimFunc(word, unicode.IsPunct); word != "" {
			all = append(all, word)
		}
	}
	if len(all) == 0 {
		return ""
	}
	return " " + strings.Join(all, " ") + " "
}

func (m *model) admit(email string, accept bool) tea.Cmd {
	result := bold.Render(clean(email)) + " can log in now."
	if !accept {
		result = bold.Render(clean(email)) + " cannot log in."
	}
	return m.ask(func(ctx context.Context) ([]string, error) {
		return []string{result}, m.client.Admit(ctx, email, accept)
	})
}

// gotRequests tells the admin who is new among those waiting to be let in.
func (m *model) gotRequests(list []api.AdmissionRequest) {
	var fresh []string
	for _, r := range list {
		known := slices.ContainsFunc(m.requests, func(old api.AdmissionRequest) bool { return old.Email == r.Email })
		if !known {
			fresh = append(fresh, clean(r.Email))
		}
	}
	m.requests = list
	if len(fresh) > 3 {
		m.notice(fmt.Sprintf("%d people are asking to join. /requests shows them.", len(fresh)))
		return
	}
	for _, email := range fresh {
		m.notice(bold.Render(email) + " is asking to join. /accept " + email + " lets them in.")
	}
}

func (m *model) showRequests() {
	switch {
	case !m.user.Admin:
		m.problem(m.current, "Only the admin can see who is asking to join.")
	case len(m.requests) == 0:
		m.notice("Nobody is waiting to be let in.")
	default:
		for _, r := range m.requests {
			m.notice(bold.Render(clean(r.Email)) + " · since " + r.Requested.Local().Format(sessionTime))
		}
		m.notice("To answer: /accept <email> or /decline <email>")
	}
}

// ask runs a request and shows its result.
func (m *model) ask(request func(context.Context) ([]string, error)) tea.Cmd {
	return m.inSession(func() tea.Msg {
		notices, err := request(m.ctx)
		return answerMsg{notices, err}
	})
}

func (m *model) leaveWindow(w *window) tea.Cmd {
	switch {
	case w == m.home:
		m.notice("There is nothing to leave here. /quit closes httchat.")
	case w.gone:
		m.remove(w)
	case w.peer == "":
		w.leaving = true
		return m.inSession(func() tea.Msg { return leftMsg{w, m.client.LeaveChannel(m.ctx, w.channel.Name)} })
	default:
		m.remove(w)
		var cmds []tea.Cmd
		for _, t := range []*talk{w.talk, w.invitation} {
			if t.live() {
				cmds = append(cmds, m.end(t))
				m.warnLost(m.current, w, t)
			}
		}
		return tea.Batch(cmds...)
	}
	return nil
}

// invitationFor finds the window of an invitation: the one of that person or, if
// there is no alias, the one on screen or the only one there is.
func (m *model) invitationFor(alias string) *window {
	if alias != "" {
		if w := m.privateWindow(alias); w != nil && w.invitation != nil {
			return w
		}
		return nil
	}
	if m.current.invitation != nil {
		return m.current
	}
	var found *window
	for _, w := range m.windows {
		if w.invitation == nil {
			continue
		}
		if found != nil {
			return nil
		}
		found = w
	}
	return found
}

func describeChannels(list []api.Channel) []string {
	var lines []string
	for _, c := range list {
		line := "#" + clean(c.Name)
		if c.Private {
			line += " · " + privateText.Render("private")
		}
		if c.Owner != "" {
			line += " · of " + who(c.Owner)
		}
		if c.Member {
			line += " · " + greenText.Render("you are in it")
		}
		lines = append(lines, line)
	}
	return append(lines, "To join one: /join <name>")
}

func describeMembers(list []api.Member) string {
	var names []string
	for _, u := range list {
		name := who(u.Alias)
		if u.Owner {
			name += " " + yellowText.Render("(owner)")
		}
		if !u.Online {
			name += faint.Render(" (offline)")
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

const sessionTime = "Jan 2 15:04"

func describeSessions(list []api.Session) []string {
	var lines []string
	for _, s := range list {
		line := fmt.Sprintf("%s · %s · opened %s · last used %s", actionText.Render(strconv.FormatInt(s.ID, 10)),
			bold.Render(clean(s.Device)), s.Created.Local().Format(sessionTime), s.LastUsed.Local().Format(sessionTime))
		if s.Current {
			line += " · " + greenText.Render("this one")
		}
		lines = append(lines, line)
	}
	return append(lines, "To close one: /close <n>")
}
