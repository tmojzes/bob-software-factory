// Package jsonobj finds a JSON object in a model's reply, which may have prose
// or a code fence around it.
package jsonobj

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Outer is the JSON object the reply starts, from its first `{`. Unlike
// First it does not skip a first object that cannot be read to find one inside
// it, so a broken object is reported and not mistaken for a smaller one.
func Outer(text string) (json.RawMessage, error) {
	i := strings.IndexByte(text, '{')
	if i < 0 {
		return nil, errors.New("the reply has no JSON object: reply with one JSON object in the shape asked for")
	}
	var object json.RawMessage
	if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&object); err != nil {
		return nil, fmt.Errorf("the reply's JSON object could not be read: %w: every key and text must be in double quotes, and a value is text, a number, true, false, a list or an object", err)
	}
	return object, nil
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
