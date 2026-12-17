package runtime

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTranscriptRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step.jsonl")
	tr, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript on a missing file: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenTranscript created the file: %v", err)
	}

	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	wantMessages := []Message{
		{Role: "user", Content: "prime"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call-1", Name: "bash", Arguments: `{"command":"echo hi"}`}}},
		{Role: "tool", Content: "hi\n", Name: "bash", ToolCallID: "call-1"},
	}
	wantEvents := []Event{
		{Time: at, Kind: "tool-call", Text: "bash", ToolCall: ToolCall{ID: "call-1", Name: "bash", Arguments: `{"command":"echo hi"}`}},
		{Time: at.Add(time.Second), Kind: "final", Text: "done"},
	}
	for _, m := range wantMessages {
		if err := tr.AppendMessage(m); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	for _, e := range wantEvents {
		if err := tr.AppendEvent(e); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("transcript mode = %o, want 600", got)
	}

	// One JSON object per line, typed "message" or "event".
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if want := len(wantMessages) + len(wantEvents); len(lines) != want {
		t.Fatalf("transcript has %d lines, want %d:\n%s", len(lines), want, raw)
	}
	for i, line := range lines {
		var wrapper struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
			Event   json.RawMessage `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &wrapper); err != nil {
			t.Fatalf("line %d is not a JSON object: %v\n%s", i, err, line)
		}
		if i < len(wantMessages) {
			if wrapper.Type != "message" || wrapper.Message == nil || wrapper.Event != nil {
				t.Errorf("line %d = %s, want a message record", i, line)
			}
		} else if wrapper.Type != "event" || wrapper.Event == nil || wrapper.Message != nil {
			t.Errorf("line %d = %s, want an event record", i, line)
		}
	}

	reopened, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript: %v", err)
	}
	if got := reopened.Messages(); !reflect.DeepEqual(got, wantMessages) {
		t.Errorf("Messages() = %#v, want %#v", got, wantMessages)
	}
	gotEvents := reopened.Events()
	if len(gotEvents) != len(wantEvents) {
		t.Fatalf("Events() has %d, want %d", len(gotEvents), len(wantEvents))
	}
	for i, want := range wantEvents {
		got := gotEvents[i]
		if !got.Time.Equal(want.Time) || got.Kind != want.Kind || got.Text != want.Text || got.ToolCall != want.ToolCall {
			t.Errorf("Events()[%d] = %#v, want %#v", i, got, want)
		}
	}
}

func TestTranscriptTruncatedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step.jsonl")
	tr, err := OpenTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	first := Message{Role: "user", Content: "first"}
	if err := tr.AppendMessage(first); err != nil {
		t.Fatal(err)
	}

	// A kill caught a record mid-write, so its last line has no newline.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"message","message":{"role":"user","content":"hal`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript with a truncated line: %v", err)
	}
	if got, want := reopened.Messages(), []Message{first}; !reflect.DeepEqual(got, want) {
		t.Errorf("Messages() = %#v, want %#v", got, want)
	}
	if got := reopened.Events(); len(got) != 0 {
		t.Errorf("Events() = %#v, want none", got)
	}

	// The half line is gone from the file, so a later append stays readable.
	second := Message{Role: "assistant", Content: "second"}
	if err := reopened.AppendMessage(second); err != nil {
		t.Fatal(err)
	}
	again, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript after appending past a truncated line: %v", err)
	}
	if got, want := again.Messages(), []Message{first, second}; !reflect.DeepEqual(got, want) {
		t.Errorf("Messages() = %#v, want %#v", got, want)
	}
}

// ReadTranscript is for a viewer: it reads what is complete and never
// changes the file, so a runtime that is still appending to it is not cut.
func TestReadTranscriptLeavesTheFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-1.jsonl")
	tr, err := OpenTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendEvent(Event{Kind: "final", Text: "one"}); err != nil {
		t.Fatal(err)
	}
	// A line that is being written: no newline yet.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"event","event":{"kind":"fin`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	read, err := ReadTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := read.Events(); len(got) != 1 || got[0].Text != "one" {
		t.Errorf("events = %+v", got)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("the file was changed:\nbefore %q\nafter  %q", before, after)
	}
	if got, err := ReadTranscript(filepath.Join(t.TempDir(), "none.jsonl")); err != nil || len(got.Events()) != 0 {
		t.Errorf("a missing file: %+v, %v", got, err)
	}
}
