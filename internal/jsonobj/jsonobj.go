// Package jsonobj finds a JSON object in a model's reply, which may have prose
// or a code fence around it.
package jsonobj

import (
	"encoding/json"
	"strings"
)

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
