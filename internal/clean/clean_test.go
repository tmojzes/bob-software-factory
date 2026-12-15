package clean

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "hello\n\tworld", "hello\n\tworld"},
		{"ansi", "red\x1b[31mtext\x1b[0m", "red�[31mtext�[0m"},
		{"osc title", "x\x1b]0;owned\x07y", "x�]0;owned�y"},
		{"osc 52", "\x1b]52;c;ZXZpbA==\x07", "�]52;c;ZXZpbA==�"},
		{"carriage return", "one\rtwo", "one�two"},
		{"crlf", "one\r\ntwo", "one\ntwo"},
		{"bell", "ding\a", "ding�"},
		{"bidi override", "a\u202eb", "a�b"},
		{"invalid utf-8", "a\xffb", "a�b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := String(tc.in); got != tc.want {
				t.Errorf("String(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	// The bytes that drive a terminal are gone, whatever else was kept.
	for _, in := range []string{"\x1b[2J", "\x1b]52;c;eA==\x07", "\u202e", "\xff"} {
		got := String(in)
		if strings.ContainsAny(got, "\x1b\a") {
			t.Errorf("String(%q) kept a control byte: %q", in, got)
		}
	}
}
