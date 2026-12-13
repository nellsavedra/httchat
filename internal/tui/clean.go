package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// clean puts text that comes from the server on a single line and removes anything
// that could tamper with the terminal: ANSI sequences, control characters, and
// marks that are invisible or change the direction of the text.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t', '\v', '\f', '\u0085', ' ', ' ':
			return ' ' // a line break would allow faking someone else's message
		}
		return r
	}, s)
	s = ansi.Strip(s)
	return strings.Map(func(r rune) rune {
		switch {
		case r == '‍': // joins compound emoji
			return r
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}
