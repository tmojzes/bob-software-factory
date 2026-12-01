package cli

import (
	"cmp"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// cleaner writes text without what could change what the terminal shows, since
// much of what is printed is text of Bob, git, gh or a feature. A Write must
// not end within a character.
type cleaner struct {
	w io.Writer
	// used means that something was written, and err is the first error of it.
	used bool
	err  error
}

func (c *cleaner) Write(p []byte) (int, error) {
	c.used = true
	if _, err := io.WriteString(c.w, clean(string(p))); err != nil {
		c.err = cmp.Or(c.err, err)
		return 0, err
	}
	return len(p), nil
}

// printf prints, and leaves an error in c.err.
func (c *cleaner) printf(format string, args ...any) { _, _ = fmt.Fprintf(c, format, args...) }

// clean replaces control characters other than newline and tab, so also the
// start of every escape sequence, and what is not UTF-8.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, string(unicode.ReplacementChar)), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && isControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// isControl also finds what changes the order that text is shown in.
func isControl(r rune) bool {
	return unicode.IsControl(r) || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// oneLine puts text on one line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// plainLine is one line of characters that are shown, and of spaces.
func plainLine(s string) string {
	return oneLine(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsPrint(r):
			return r
		}
		return -1
	}, s))
}

// clip is the first n characters of a text.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
