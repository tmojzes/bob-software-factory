// Package clean strips from text what could change how a terminal shows it:
// control characters, the sequences that reorder text, and invalid UTF-8.
// Much of what the factory prints is text of an agent, a repository or a
// command, and none of them may drive the terminal.
package clean

import (
	"strings"
	"unicode"
)

// String replaces control characters other than newline and tab, so also the
// start of every escape sequence, and what is not UTF-8.
func String(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, string(unicode.ReplacementChar)), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && IsControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// IsControl also finds what changes the order that text is shown in.
func IsControl(r rune) bool {
	return unicode.IsControl(r) || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}
