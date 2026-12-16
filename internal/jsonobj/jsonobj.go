// Package jsonobj finds a JSON object in a model's reply, which may have prose
// or a code fence around it.
package jsonobj

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrNone is what Last returns for a reply with nothing that looks like JSON.
var ErrNone = errors.New("the reply has no JSON object: reply with one JSON object in the shape asked for")

// Last is the decision in a reply: the last JSON object in it. If the reply
// has fenced code blocks, it is the last block whose content is a JSON object.
// If not, it is the last top-level object that reads. A `{` that does not
// start JSON, such as `{pieces}` or `{x}` in prose, is skipped. An object that
// looks like JSON, because its `{` is followed by a quote or a `}`, but does
// not read, is an error that says why, unless a later object does read. A
// reply with nothing that looks like JSON gives ErrNone.
func Last(text string) (json.RawMessage, error) {
	var objects []found
	var brokenErr error
	brokenAt := -1
	for i := 0; i < len(text); {
		j := strings.IndexByte(text[i:], '{')
		if j < 0 {
			break
		}
		i += j
		if !looksLikeJSON(text[i+1:]) {
			i++
			continue
		}
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			brokenErr, brokenAt = err, i
			i = max(i+1, matchEnd(text, i))
			continue
		}
		objects = append(objects, found{i, raw})
		i += max(1, int(dec.InputOffset()))
	}
	pick := found{at: -1}
	for _, f := range fenced(text) {
		pick = found{f.at, f.raw}
	}
	if pick.at < 0 && len(objects) > 0 {
		pick = objects[len(objects)-1]
	}
	switch {
	case brokenAt > pick.at:
		return nil, fmt.Errorf("the reply's JSON object could not be read: %w: every key and text must be in double quotes, and a value is text, a number, true, false, a list or an object", brokenErr)
	case pick.at >= 0:
		return pick.raw, nil
	}
	return nil, ErrNone
}

// found is a JSON object, and where it starts in the reply.
type found struct {
	at  int
	raw json.RawMessage
}

// fenced are the fenced code blocks of text whose content is one JSON object,
// with where the object starts.
func fenced(text string) []found {
	var out []found
	open, start := 0, 0
	for pos := 0; pos < len(text); {
		end := strings.IndexByte(text[pos:], '\n')
		next := len(text)
		if end >= 0 {
			next = pos + end + 1
		}
		line := strings.TrimSpace(text[pos:next])
		ticks := len(line) - len(strings.TrimLeft(line, "`"))
		switch {
		case open == 0 && ticks >= 3:
			open, start = ticks, next
		case open > 0 && ticks >= open && strings.Trim(line, "`") == "":
			content := text[start:pos]
			if body := strings.TrimSpace(content); strings.HasPrefix(body, "{") && json.Valid([]byte(body)) {
				out = append(out, found{start + strings.Index(content, body), json.RawMessage(body)})
			}
			open = 0
		}
		pos = next
	}
	return out
}

// looksLikeJSON says whether rest, which follows a `{`, starts the way an
// object does: with a quote, after any space, or with a `}` right away. So
// `{}` is an object, and the `{ }` inside `{{ }}` is prose.
func looksLikeJSON(rest string) bool {
	if strings.HasPrefix(rest, "}") {
		return true
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	return strings.HasPrefix(rest, `"`)
}

// matchEnd is where the braces that open at text[i] close, or the end of
// text. Braces in a string do not count.
func matchEnd(text string, i int) int {
	depth, inString := 0, false
	for ; i < len(text); i++ {
		switch c := text[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == '{':
			depth++
		case c == '}':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return len(text)
}

// First is the first JSON object in text.
func First(text string) (json.RawMessage, bool) {
	for i := strings.IndexByte(text, '{'); i >= 0; {
		var object json.RawMessage
		if json.NewDecoder(strings.NewReader(text[i:])).Decode(&object) == nil {
			return object, true
		}
		next := strings.IndexByte(text[i+1:], '{')
		if next < 0 {
			break
		}
		i += next + 1
	}
	return nil, false
}
