package tui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nellsavedra/httchat/internal/api"
)

// What people who come from IRC expect: actions with /me, their alias stands out
// when someone names them, Tab completes, and the commands have their IRC names too.

// actionPrefix starts a message that says what someone is doing, as /me on IRC.
// Other clients show the text as it is, which still reads well.
const actionPrefix = "/me "

// The names that IRC gives to some commands.
var ircNames = map[string]string{
	"/list":  "/channels",
	"/names": "/who",
	"/part":  "/leave",
	"/query": "/msg",
	"/j":     "/join",
}

var (
	mentionText = yellowText.Bold(true).Reverse(true)
	mentionTime = yellowText.Bold(true)
)

// mentions finds where a text names someone: their alias as a whole word, in any
// case and with or without @. Aliases are ASCII, so the positions are the same in
// the text and in its lowercase version. A letter around it, accented or not, makes
// it part of another word: "ana" is not named in "mañana".
func mentions(text, alias string) [][2]int {
	if alias == "" {
		return nil
	}
	lower, name := asciiLower(text), asciiLower(alias)
	var found [][2]int
	for at := 0; ; {
		i := strings.Index(lower[at:], name)
		if i < 0 {
			return found
		}
		start, end := at+i, at+i+len(name)
		at = end
		before, _ := utf8.DecodeLastRuneInString(lower[:start])
		after, _ := utf8.DecodeRuneInString(lower[end:])
		if inWord(before) || inWord(after) {
			continue
		}
		if start > 0 && lower[start-1] == '@' {
			start--
		}
		found = append(found, [2]int{start, end})
	}
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func inWord(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// mentionsMe says whether a message from someone else names the user.
func mentionsMe(msg *api.Message, me string) bool {
	return !strings.EqualFold(msg.Alias, me) && len(mentions(clean(msg.Text), me)) > 0
}

// messageLine is how a message reads after the time: "alias: text", or "* alias
// text" for an action. What names the user stands out.
func messageLine(msg *api.Message, me string) (line string, forMe bool) {
	alias, text := clean(msg.Alias), clean(msg.Text)
	style := aliasStyle(alias)
	name := style.Render(alias) + ": "
	if action, ok := strings.CutPrefix(text, actionPrefix); ok {
		name, text = style.Render("* "+alias)+" ", action
	}
	if strings.EqualFold(alias, me) {
		return name + text, false
	}
	found := mentions(text, me)
	var b strings.Builder
	last := 0
	for _, f := range found {
		b.WriteString(text[last:f[0]])
		b.WriteString(mentionText.Render(text[f[0]:f[1]]))
		last = f[1]
	}
	b.WriteString(text[last:])
	return name + b.String(), len(found) > 0
}

// forMe counts the unread messages of a window that are meant for the user: those
// that name them in a channel, and all of them in a private conversation.
func (m *model) forMe(w *window) int {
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
		if mentionsMe(e.msg, m.user.Alias) {
			n++
		}
	}
	return n
}

// bell rings the terminal for something meant for the user that they may not have
// seen. Many terminals then mark the tab or the app.
func (m *model) bell(w *window) tea.Cmd {
	if !m.blurred && w == m.current && w.view.AtBottom() {
		return nil
	}
	return tea.Raw("\a")
}

// completion is what Tab has suggested. Pressing it again goes to the next option,
// while the text is still the one it left and there is more than one.
type completion struct {
	shown   string
	before  string // text before the word, which stays as it is
	after   string // text after the cursor
	options []string
	index   int
}

// complete finishes the word before the cursor: a command at the start, a channel
// after #, or else an alias. It returns false if there is nothing to complete.
func (m *model) complete() bool {
	c := &m.completion
	value := m.input.Value()
	if value != c.shown || len(c.options) < 2 {
		runes := []rune(value)
		pos := min(m.input.Position(), len(runes))
		before := string(runes[:pos])
		start := strings.LastIndex(before, " ") + 1
		word := before[start:]
		if word == "" {
			return false
		}
		*c = completion{before: before[:start], after: string(runes[pos:]), options: m.completions(word, start == 0)}
		if len(c.options) == 0 {
			return false
		}
	} else {
		c.index = (c.index + 1) % len(c.options)
	}
	text := c.before + c.options[c.index]
	c.shown = text + c.after
	m.input.SetValue(c.shown)
	m.input.SetCursor(len([]rune(text)))
	return true
}

// completions lists what a word can become, the most likely first.
func (m *model) completions(word string, first bool) []string {
	var names []string
	suffix := " "
	switch {
	case strings.HasPrefix(word, "/") && first:
		names = commandNames(help)
		if m.user.Admin {
			names = append(names, commandNames(adminHelp)...)
		}
		names = append(names, "/help")
	case strings.HasPrefix(word, "#"):
		for _, w := range m.windows {
			if w.peer == "" {
				names = append(names, w.title())
			}
		}
	default:
		at := ""
		if strings.HasPrefix(word, "@") {
			at = "@"
		}
		if first && at == "" {
			suffix = ": " // as on IRC, to talk to someone
		}
		for _, alias := range m.aliases() {
			names = append(names, at+alias)
		}
	}
	var options []string
	for _, name := range names {
		fits := len(name) >= len(word) && strings.EqualFold(name[:len(word)], word)
		if fits && !slices.Contains(options, name+suffix) {
			options = append(options, name+suffix)
		}
	}
	return options
}

// aliases are the people the user may want to name: first those who wrote last
// in this window, then the others.
func (m *model) aliases() []string {
	var list []string
	add := func(alias string) {
		alias = clean(alias)
		if alias != "" && !strings.EqualFold(alias, m.user.Alias) && !slices.Contains(list, alias) {
			list = append(list, alias)
		}
	}
	for _, w := range append([]*window{m.current}, m.windows...) {
		add(w.peer)
		for _, e := range slices.Backward(w.entries) {
			if e.msg != nil {
				add(e.msg.Alias)
			}
		}
	}
	return list
}

func commandNames(text string) []string {
	var names []string
	for _, c := range commandPattern.FindAllStringSubmatch(text, -1) {
		names = append(names, c[2])
	}
	return names
}

// recall goes through what the user has sent from this window: back with Ctrl+P
// and forward with Ctrl+N, down to what they were typing.
func (m *model) recall(by int) {
	w := m.current
	if w.recall == len(w.typed) {
		w.typing = m.input.Value()
	}
	i := w.recall + by
	if i < 0 || i > len(w.typed) {
		return
	}
	w.recall = i
	text := w.typing
	if i < len(w.typed) {
		text = w.typed[i]
	}
	m.input.SetValue(text)
	m.input.CursorEnd()
}

const maxTyped = 50

// remember keeps what the user has sent, only in memory and only for this window:
// what was said in private cannot come back in a channel.
func (w *window) remember(text string) {
	if n := len(w.typed); n == 0 || w.typed[n-1] != text {
		w.typed = append(w.typed, text)
		if len(w.typed) > maxTyped {
			w.typed = slices.Delete(w.typed, 0, len(w.typed)-maxTyped)
		}
	}
	w.recall, w.typing = len(w.typed), ""
}

// windowTitle tells, in the title of the terminal, how many messages are waiting
// for the user. It shows in the tab even with another program in front.
func (m *model) windowTitle() string {
	n := 0
	for _, w := range m.windows {
		n += m.forMe(w)
	}
	if n == 0 || m.screen != screenChat {
		return "httchat"
	}
	return "(" + atMost99(n) + ") httchat"
}
