package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
)

// Transcript is a step's append-only JSONL log: one JSON object per line,
// either {"type":"message","message":{...}} or
// {"type":"event","event":{...}}. It is created on the first append, with
// mode 0600, and reopening it restores the conversation for a resume.
type Transcript struct {
	path string

	mu       sync.Mutex
	messages []Message
	events   []Event
}

// record is one line of a transcript.
type record struct {
	Type    string   `json:"type"`
	Message *Message `json:"message,omitempty"`
	Event   *Event   `json:"event,omitempty"`
}

// ReadTranscript reads the transcript at path without ever writing to it, for
// a viewer. A final line without its newline may be one that is being written
// now, so it is left out, and the file is left as it is. A missing file is an
// empty transcript.
func ReadTranscript(path string) (*Transcript, error) {
	t := &Transcript{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("transcript %s: %w", path, err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if err := t.decode(line); err != nil {
			return nil, fmt.Errorf("transcript %s: %w", path, err)
		}
	}
	return t, nil
}

// OpenTranscript opens the transcript at path, which need not exist yet. A
// final line without its newline is a record a kill caught mid-write: it is
// dropped, and the file is truncated to the last complete line, so appending
// after it stays readable.
func OpenTranscript(path string) (*Transcript, error) {
	t := &Transcript{path: path}

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("transcript %s: %w", path, err)
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("transcript %s: %w", path, err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
		if err := f.Truncate(int64(len(data))); err != nil {
			return nil, fmt.Errorf("transcript %s: %w", path, err)
		}
	}

	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if err := t.decode(line); err != nil {
			return nil, fmt.Errorf("transcript %s: %w", path, err)
		}
	}
	return t, nil
}

// decode adds the record on line to the transcript.
func (t *Transcript) decode(line string) error {
	var r record
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		return err
	}
	switch r.Type {
	case "message":
		if r.Message == nil {
			return errors.New("message record without a message")
		}
		t.messages = append(t.messages, *r.Message)
	case "event":
		if r.Event == nil {
			return errors.New("event record without an event")
		}
		t.events = append(t.events, *r.Event)
	default:
		return fmt.Errorf("unknown record type %q", r.Type)
	}
	return nil
}

// Messages is the conversation so far, in order.
func (t *Transcript) Messages() []Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.messages)
}

// Events is what has happened so far, in order.
func (t *Transcript) Events() []Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.events)
}

// AppendMessage appends m to the transcript file and the conversation.
func (t *Transcript) AppendMessage(m Message) error {
	return t.append(record{Type: "message", Message: &m}, func() {
		t.messages = append(t.messages, m)
	})
}

// AppendEvent appends e to the transcript file and the events.
func (t *Transcript) AppendEvent(e Event) error {
	return t.append(record{Type: "event", Event: &e}, func() {
		t.events = append(t.events, e)
	})
}

// append writes one record line and, once it is written, keeps it in memory.
func (t *Transcript) append(r record, keep func()) error {
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("transcript %s: %w", t.path, err)
	}
	line = append(line, '\n')

	t.mu.Lock()
	defer t.mu.Unlock()

	f, err := os.OpenFile(t.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("transcript %s: %w", t.path, err)
	}
	_, werr := f.Write(line)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return fmt.Errorf("transcript %s: %w", t.path, err)
	}
	keep()
	return nil
}
