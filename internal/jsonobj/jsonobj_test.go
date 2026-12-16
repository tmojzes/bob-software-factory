package jsonobj

import "testing"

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

func TestOuter(t *testing.T) {
	got, err := Outer("Here:\n```json\n{\"a\":{\"b\":2}}\n```")
	if err != nil || string(got) != `{"a":{"b":2}}` {
		t.Errorf("Outer = %s, %v", got, err)
	}
	// The inner object is whole, but the outer one is not read.
	if got, err := Outer(`{"a":{"b":2},"c":oops}`); err == nil {
		t.Errorf("Outer = %s, want an error", got)
	}
	if _, err := Outer("no object"); err == nil {
		t.Error("Outer found an object in no object")
	}
}
