package tui

import (
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nellsavedra/httchat/internal/private"
)

// Basic colors: each terminal adapts them to its theme, light or dark.
var (
	plain      = lipgloss.NewStyle()
	faint      = plain.Faint(true)
	bold       = plain.Bold(true)
	redText    = plain.Foreground(lipgloss.Color("1"))
	greenText  = plain.Foreground(lipgloss.Color("2"))
	yellowText = plain.Foreground(lipgloss.Color("3"))
	// Private windows have another color, to make it clear where the text goes.
	privateText = plain.Foreground(lipgloss.Color("5"))
	// What can be typed or pressed: commands and keys.
	actionText  = plain.Foreground(lipgloss.Color("6"))
	aliasColors = []string{"2", "3", "4", "5", "6"}
)

func aliasStyle(alias string) lipgloss.Style {
	h := fnv.New32a()
	h.Write([]byte(alias))
	return bold.Foreground(lipgloss.Color(aliasColors[h.Sum32()%uint32(len(aliasColors))]))
}

// who is an alias in its color, as in the messages.
func who(alias string) string {
	alias = clean(alias)
	return aliasStyle(alias).Render(alias)
}

var logo = actionText.Bold(true).Render("httchat")

// prompt goes before the text being typed. In private windows it has their color.
func (m *model) prompt() string {
	if m.screen != screenChat {
		return actionText.Render("> ")
	}
	end := faint.Render("> ")
	if m.current.peer != "" {
		end = privateText.Render("> ")
	}
	return who(m.user.Alias) + end
}

// What goes before each kind of notice, where messages have the time.
var (
	infoMargin    = faint.Render("  --  ")
	problemMargin = redText.Bold(true).Render("  !!  ")
	helpMargin    = strings.Repeat(" ", timeWidth)
)

// info is a notice. Its text can have parts that are already styled, like aliases.
func info(text string) entry {
	return entry{notice: highlight(text, faint, actionText), margin: infoMargin}
}

// problem is a notice that something went wrong.
func problem(text string) entry {
	return entry{notice: highlight(text, redText, actionText), margin: problemMargin}
}

// helpLines styles a help text: the commands in the first column, in bold, and what
// they do in plain text, without a margin so that it reads as a table.
func helpLines(text string, action lipgloss.Style) []entry {
	var out []entry
	for line := range strings.SplitSeq(text, "\n") {
		left, right := "", line
		if i := strings.Index(line, "  "); i >= 0 {
			gap := len(line[i:]) - len(strings.TrimLeft(line[i:], " "))
			left, right = line[:i+gap], line[i+gap:]
		}
		notice := highlight(left, plain, action.Bold(true)) + highlight(right, plain, action)
		out = append(out, entry{notice: notice, margin: helpMargin})
	}
	return out
}

// notice shows a line from the TUI itself in the window on screen.
func (m *model) notice(text string) { m.say(m.current, text) }

func (m *model) say(w *window, text string) { w.show(info(text)) }

// problem shows what went wrong in the window it is about.
func (m *model) problem(w *window, text string) { w.show(problem(text)) }

var (
	// Lipgloss ends what it styles with a reset. Text from the server cannot have
	// any of this, because clean removes it.
	styledRun      = regexp.MustCompile(`\x1b\[[0-9;]*m.*?\x1b\[0?m`)
	wordRun        = regexp.MustCompile(`\s+|\S+`)
	channelName    = regexp.MustCompile(`^#[a-z0-9_-]{2,30}$`)
	argument       = regexp.MustCompile(`^<[a-z]+>$`)
	commandPattern = regexp.MustCompile(`(^|\s)(/[a-z]+)`)
	commands       = commandNames(help + "\n" + adminHelp)
	keyNames       = []string{"/help", "Tab", "Shift+Tab", "Alt+1", "Alt+9", "Ctrl+P", "Ctrl+N", "PgUp", "PgDn", "Enter", "Esc", "Ctrl+C", "//text"}
)

// isAction says whether a word is a command or a key, so that it gets its color.
func isAction(word string) bool {
	return slices.Contains(keyNames, word) || slices.Contains(commands, word)
}

// highlight gives their color to the words that mean something in httchat:
// commands and keys, channels, and what goes in place of <something>. The rest
// gets base, and what was already styled stays as it is.
func highlight(text string, base, action lipgloss.Style) string {
	var b strings.Builder
	last := 0
	for _, run := range styledRun.FindAllStringIndex(text, -1) {
		b.WriteString(highlightWords(text[last:run[0]], base, action))
		b.WriteString(text[run[0]:run[1]])
		last = run[1]
	}
	b.WriteString(highlightWords(text[last:], base, action))
	return b.String()
}

func highlightWords(text string, base, action lipgloss.Style) string {
	var b strings.Builder
	pending := "" // what goes in the base style
	flush := func() {
		if pending != "" {
			b.WriteString(base.Render(pending))
			pending = ""
		}
	}
	for _, word := range wordRun.FindAllString(text, -1) {
		core := strings.TrimLeft(word, "(")
		lead := word[:len(word)-len(core)]
		core = strings.TrimRight(core, ".,;:)")
		trail := word[len(lead)+len(core):]
		var style lipgloss.Style
		switch {
		case isAction(core):
			style = action
		case channelName.MatchString(core):
			style = bold
		case argument.MatchString(core):
			style = base.Italic(true)
		default:
			pending += word
			continue
		}
		pending += lead
		flush()
		b.WriteString(style.Render(core))
		pending = trail
	}
	flush()
	return b.String()
}

// show adds an entry, without moving the window if the user is reading something
// older: many notices come from what others do.
func (w *window) show(e entry) {
	bottom := w.view.AtBottom()
	w.add(e)
	w.refresh(bottom)
	w.unseen = !bottom
}

// tell says something about a window, which may not be the one on screen.
func (m *model) tell(w *window, text string) {
	m.say(w, text)
	if w != m.current {
		m.notice(text)
	}
}

func (w *window) add(e entry) {
	w.entries = append(w.entries, e)
	if len(w.entries) > maxEntries {
		w.entries = append([]entry(nil), w.entries[maxEntries/4:]...)
		w.relayout()
		return
	}
	w.lines = append(w.lines, w.layout(e)...)
}

// relayout wraps every line again, for example when the width changes.
func (w *window) relayout() {
	w.lines, w.lastDay = nil, ""
	for _, e := range w.entries {
		w.lines = append(w.lines, w.layout(e)...)
	}
}

func (w *window) refresh(toBottom bool) {
	w.view.SetContentLines(w.lines)
	if toBottom {
		w.view.GotoBottom()
		w.unseen = false
	}
}

const timeWidth = len("15:04 ")

// layout splits an entry into lines. Only the first one has the time and alias;
// the rest are indented so they cannot pass for another message.
func (w *window) layout(e entry) []string {
	var out []string
	head, body := e.margin, e.notice
	if e.msg != nil {
		at := e.msg.Created.Local()
		if day := at.Format("2006-01-02"); day != w.lastDay {
			w.lastDay = day
			out = append(out, faint.Render("── "+day+" ──"))
		}
		var forMe bool
		body, forMe = messageLine(e.msg, w.self)
		head = faint.Render(at.Format("15:04")) + " "
		if forMe {
			head = mentionTime.Render(at.Format("15:04")) + " "
		}
	}
	// lipgloss.Wrap styles each line again, so a line on its own keeps its colors.
	for i, line := range strings.Split(lipgloss.Wrap(body, max(w.width-timeWidth, 10), ""), "\n") {
		if i > 0 {
			head = strings.Repeat(" ", timeWidth)
		}
		out = append(out, head+line)
	}
	return out
}

func (w *window) resize(width, height int) {
	bottom := w.view.AtBottom()
	w.width = width
	w.view.SetWidth(width)
	w.view.SetHeight(max(height-3, 1))
	w.relayout()
	w.refresh(bottom)
}

func (m *model) resize() {
	m.input.SetWidth(max(m.width-ansi.StringWidth(m.input.Prompt)-1, 1))
	m.home.resize(m.width, m.height)
	for _, w := range m.windows {
		w.resize(m.width, m.height)
	}
}

func (m *model) View() tea.View {
	var lines []string
	if m.screen == screenChat {
		lines = m.chatLines()
	} else {
		lines = m.loginLines()
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, m.width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	v.WindowTitle = m.windowTitle()
	v.ReportFocus = true // what arrives in the background is not read
	if c := m.input.Cursor(); c != nil && m.screen != screenStart {
		c.Position.Y += len(lines) - 1 // the input is always the last line
		v.Cursor = c
	}
	return v
}

func (m *model) chatLines() []string {
	state := redText.Render("○ offline, retrying")
	if m.connected {
		state = greenText.Render("● connected")
	}
	tabs := m.tabs(m.width - ansi.StringWidth(state) - 1)
	gap := max(m.width-ansi.StringWidth(tabs)-ansi.StringWidth(state), 1)
	lines := []string{tabs + strings.Repeat(" ", gap) + state}
	lines = append(lines, strings.Split(m.current.view.View(), "\n")...)
	return append(lines, m.rule(), m.input.View())
}

// tabs lists the windows, dropping the first ones if the current one does not fit.
func (m *model) tabs(width int) string {
	var tabs []string
	current := 0
	for i, w := range m.windows {
		label, style, count := w.title(), faint, ""
		if n := m.unreadCount(w); n > 0 {
			countStyle := yellowText
			if w.peer == "" && m.forMe(w) > 0 {
				countStyle = redText // someone named the user
			}
			style, count = bold, countStyle.Bold(true).Render("("+atMost99(n)+")")
		}
		if w.peer != "" {
			style = style.Inherit(privateText)
		}
		if w == m.current {
			current, style = i, bold.Reverse(true)
		}
		tabs = append(tabs, style.Render(label)+count)
	}
	if len(tabs) == 0 {
		return logo
	}
	first := 0
	for first < current && ansi.StringWidth("‹ "+strings.Join(tabs[first:current+1], " ")+"›") > width {
		first++
	}
	line := strings.Join(tabs[first:], " ")
	if first > 0 {
		line = "‹ " + line
	}
	return ansi.Truncate(line, max(width, 0), "›")
}

// atMost99 is for numbers of messages: only the latest ones are in memory, so a
// larger number could be wrong.
func atMost99(n int) string {
	if n > 99 {
		return "99+"
	}
	return strconv.Itoa(n)
}

// rule is the line above the input: where the text goes and what is happening there.
func (m *model) rule() string {
	w := m.current
	label, style, state := w.title(), faint, ""
	switch {
	case w.peer != "":
		style, state = privateText, w.talkState()
	case w.gone:
		state = "you are no longer here"
	case w.channel.Private:
		state = "private channel"
	}
	switch {
	case m.then != nil:
		style, state = bold, "closing the private conversations…"
	case w.unseen:
		style, state = yellowText.Bold(true), "↓ new messages (PgDn)"
	case m.busy || w.sending:
		state = "sending…"
	}
	if state != "" {
		label += " · " + state
	}
	line := "── " + label + " "
	return style.Render(line + strings.Repeat("─", max(m.width-ansi.StringWidth(line), 0)))
}

func (w *window) talkState() string {
	name := clean(w.peer)
	if w.invitation != nil {
		return name + " wants to talk: /accept or /decline"
	}
	if !w.talk.live() {
		return "closed"
	}
	waiting := ""
	if w.talk.offline {
		waiting = ", who is not connected"
	}
	switch n := w.talk.Unconfirmed(); {
	case w.talk.State() == private.Inviting:
		return "waiting for " + name + waiting
	case w.talk.State() == private.Accepting:
		return "connecting with " + name + waiting
	case n > 0 && (w.talk.late || w.talk.offline):
		return plural(n, "1 message", "%d messages") + " not confirmed by " + name + waiting
	}
	return "private, end-to-end encrypted"
}

func (m *model) loginLines() []string {
	var title, hint string
	switch m.screen {
	case screenServer:
		title = "Type the address of an httchat server"
		hint = "For example, chat.example.com · Enter to connect · Ctrl+C to quit"
	case screenStart:
		title = "Connecting to " + clean(m.client.Server()) + "…"
		hint = "Esc to change the server · Ctrl+C to quit"
	case screenEmail:
		title = "Type your email to log in to " + clean(m.client.Server())
		hint = "Enter to continue · Esc to change the server · Ctrl+C to quit"
	case screenCode:
		title = "Type the code"
		hint = "Enter to log in · Esc to change the email"
	case screenAlias:
		title = "Pick your alias"
		m.info = "It is all that others will see; your email is never shown. It cannot be changed later."
		hint = "2 to 20 unaccented letters, digits, _ or -"
	}
	lines := []string{logo, "", bold.Render(title)}
	wrap := func(text string) []string { return strings.Split(lipgloss.Wrap(text, max(m.width, 10), ""), "\n") }
	for _, text := range []string{m.info, hint} {
		if text != "" {
			lines = append(lines, wrap(highlight(text, faint, actionText))...)
		}
	}
	lines = append(lines, "")
	if m.err != "" {
		lines = append(lines, wrap(redText.Render(m.err))...)
	}
	if m.screen == screenStart {
		return lines
	}
	return append(lines, m.input.View())
}
