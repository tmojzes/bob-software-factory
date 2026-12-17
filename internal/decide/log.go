package decide

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Record is one line of the decision log: a decision, saved before the
// engine acts on it.
type Record struct {
	Time time.Time `json:"time"`
	Pass int       `json:"pass"`
	Kind string    `json:"kind"`
	// Head is the commit that an integrity decision judged. Other kinds have
	// none.
	Head     string          `json:"head,omitempty"`
	Decision json.RawMessage `json:"decision"`
}

// headChars is how many characters of a head the name of a transcript has.
const headChars = 12

// TranscriptName is the name, without its extension, of the transcript of the
// manager's ask for a decision of this kind and head. A pass can have an
// integrity check for each of its heads, so the head is in the name of that
// one. The engine, which writes the transcript, and the viewers, which find
// it, both take the name from here.
func TranscriptName(kind, head string) string {
	if kind == "integrity" && head != "" {
		return "manager-integrity-" + head[:min(len(head), headChars)]
	}
	return "manager-" + kind
}

// Transcript is TranscriptName of the record's kind and head.
func (r Record) Transcript() string { return TranscriptName(r.Kind, r.Head) }

// Append writes r as one line at the end of the log at path and syncs it. A
// torn last line, which a crash in the middle of an earlier write leaves, is
// cut off first, so the new line does not join it. It assumes one writer at a
// time for each log. A log that Append creates has its directory synced, so the
// file is not lost to a crash.
func Append(path string, r Record) error {
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("decision log: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("decision log: %w", err)
	}
	_, statErr := os.Stat(path)
	created := os.IsNotExist(statErr)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("decision log: %w", err)
	}
	if err := writeLine(f, append(line, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("decision log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("decision log: %w", err)
	}
	if created {
		if err := syncDir(filepath.Dir(path)); err != nil {
			return fmt.Errorf("decision log: %w", err)
		}
	}
	return nil
}

// syncDir makes a file just created in dir survive a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func writeLine(f *os.File, line []byte) error {
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return err
	}
	if end := len(data); end > 0 && data[end-1] != '\n' {
		keep := bytes.LastIndexByte(data, '\n') + 1
		if json.Valid(data[keep:]) {
			// A whole line that only lacks its newline.
			keep = end
			line = append([]byte{'\n'}, line...)
		}
		if err := f.Truncate(int64(keep)); err != nil {
			return err
		}
		if _, err := f.Seek(int64(keep), 0); err != nil {
			return err
		}
	} else if _, err := f.Seek(int64(len(data)), 0); err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// Read returns the records of the log at path in order. A missing file has
// none. A last line that is torn is ignored. A bad line before it is an error
// that names its line.
func Read(path string) ([]Record, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("decision log: %w", err)
	}
	var out []Record
	lines := bytes.Split(data, []byte{'\n'})
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			if i == len(lines)-1 {
				// No newline ends it: a write the crash cut short.
				break
			}
			return nil, fmt.Errorf("decision log %s: line %d: %w", path, i+1, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// Last is the decision of the given kind that was saved last for pass,
// whatever commit it is of. The bool is false if there is none.
func Last(path string, pass int, kind string) (json.RawMessage, bool, error) {
	return last(path, func(r Record) bool { return r.Pass == pass && r.Kind == kind })
}

// LastAt is Last for the decisions of one head, which is "" for a kind that
// has none.
func LastAt(path string, pass int, kind, head string) (json.RawMessage, bool, error) {
	return last(path, func(r Record) bool { return r.Pass == pass && r.Kind == kind && r.Head == head })
}

// last is the decision of the last record that is wanted.
func last(path string, wanted func(Record) bool) (json.RawMessage, bool, error) {
	records, err := Read(path)
	if err != nil {
		return nil, false, err
	}
	for _, r := range slices.Backward(records) {
		if wanted(r) {
			return r.Decision, true, nil
		}
	}
	return nil, false, nil
}

// Summary is the decision of a record in one short line, for the owner to
// read: the viewers of a job show it next to the decision's kind. A decision
// that cannot be read is said so.
func (r Record) Summary() string {
	switch {
	case r.Kind == "next":
		var n Next
		if json.Unmarshal(r.Decision, &n) != nil {
			break
		}
		switch {
		case n.Replan != nil:
			return "replan: " + oneLine(n.Replan.Reason)
		case n.Stuck != "":
			return "stuck: " + oneLine(n.Stuck)
		case n.Done != "":
			return "done: " + oneLine(n.Done)
		}
		return plural(len(n.Pieces), "piece")
	case r.Kind == "integrity":
		var v Integrity
		if json.Unmarshal(r.Decision, &v) != nil {
			break
		}
		if len(v.Findings) == 0 {
			return "clean"
		}
		return plural(len(v.Findings), "finding")
	case strings.HasPrefix(r.Kind, "conflict-"):
		var c Conflict
		if json.Unmarshal(r.Decision, &c) != nil {
			break
		}
		if c.Redo {
			return "redo: " + oneLine(c.Instruction)
		}
		return "drop"
	}
	return "a decision that cannot be read"
}

// LastReplan is the reason of the manager's last next decision, if that
// decision changed the plan for the owner to approve, and "" if not.
func LastReplan(records []Record) string {
	for _, r := range slices.Backward(records) {
		if r.Kind != "next" {
			continue
		}
		var n Next
		if json.Unmarshal(r.Decision, &n) != nil || n.Replan == nil {
			return ""
		}
		return oneLine(n.Replan.Reason)
	}
	return ""
}

// plural is n and the word, in the plural if n is not 1.
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// maxSummary is how many characters of a reason or instruction a summary
// keeps.
const maxSummary = 100

// oneLine is s on one line, cut short.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxSummary {
		return string(r[:maxSummary]) + "..."
	}
	return s
}
