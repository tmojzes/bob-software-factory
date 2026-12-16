package jsonobj

import (
	"errors"
	"strings"
	"testing"
)

func TestFirst(t *testing.T) {
	for text, want := range map[string]string{
		`{"a":1}`:                                `{"a":1}`,
		"Here:\n```json\n{\"a\":{\"b\":2}}\n```": `{"a":{"b":2}}`,
		`a { not json, then {"a":3} after`:       `{"a":3}`,
	} {
		got, ok := First(text)
		if !ok || string(got) != want {
			t.Errorf("First(%q) = %s, %v, want %s", text, got, ok, want)
		}
	}
	for _, text := range []string{"", "no object", "{ broken"} {
		if got, ok := First(text); ok {
			t.Errorf("First(%q) = %s, want none", text, got)
		}
	}
}

func TestLast(t *testing.T) {
	const fenceOpen, fenceClose = "```json\n", "\n```"
	for name, c := range map[string]struct{ text, want string }{
		"bare":                    {`{"a":1}`, `{"a":1}`},
		"prose before":            {`I'll use the {pieces} form. {"a":1}`, `{"a":1}`},
		"prose braces before":     {"{x} and {{ }} then\n" + `{"a":2}`, `{"a":2}`},
		"fence after prose brace": {"I'll use {pieces}.\n" + fenceOpen + `{"a":3}` + fenceClose, `{"a":3}`},
		"last bare object":        {`{"a":1} then {"a":2}`, `{"a":2}`},
		"inner object is not top": {`{"a":{"b":2}}`, `{"a":{"b":2}}`},
		"example then answer":     {fenceOpen + `{"a":"example"}` + fenceClose + "\nAnswer:\n" + fenceOpen + `{"a":"answer"}` + fenceClose, `{"a":"answer"}`},
		"fence beats later prose": {fenceOpen + `{"a":"answer"}` + fenceClose + "\nlike {\"a\":\"x\"} above", `{"a":"answer"}`},
		"empty object":            {`{}`, `{}`},
		"brace in a string":       {`{"a":"}{"}`, `{"a":"}{"}`},
	} {
		got, err := Last(c.text)
		if err != nil || string(got) != c.want {
			t.Errorf("%s: Last = %s, %v, want %s", name, got, err, c.want)
		}
	}
	for name, text := range map[string]string{
		"nothing":      "",
		"no brace":     "no object",
		"only prose":   "use {x} or {{ }} here",
		"open brace":   "{ broken",
		"a bare brace": "{",
	} {
		if got, err := Last(text); !errors.Is(err, ErrNone) {
			t.Errorf("%s: Last = %s, %v, want ErrNone", name, got, err)
		}
	}
	for name, text := range map[string]string{
		"unquoted value":         `Here: {"a":oops}`,
		"broken after whole one": `{"a":1} and then {"b":nope}`,
		"inner one is whole":     `{"a":{"b":2},"c":oops}`,
		"truncated":              `{"a":{"b":2},"c":`,
		"broken fence":           fenceOpen + `{"a":oops}` + fenceClose,
		"broken after fence":     fenceOpen + `{"a":1}` + fenceClose + "\nfinal:\n" + `{"a":oops}`,
	} {
		got, err := Last(text)
		if err == nil || errors.Is(err, ErrNone) || !strings.Contains(err.Error(), "could not be read") {
			t.Errorf("%s: Last = %s, %v, want an error that the JSON could not be read", name, got, err)
		}
	}
}
