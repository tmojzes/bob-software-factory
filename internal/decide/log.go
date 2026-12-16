package decide

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Record is one line of the decision log: a decision, saved before the
// engine acts on it.
type Record struct {
	Time     time.Time       `json:"time"`
	Pass     int             `json:"pass"`
	Kind     string          `json:"kind"`
	Decision json.RawMessage `json:"decision"`
}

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

// Last is the decision of the given kind that was saved last for pass. The
// bool is false if there is none.
func Last(path string, pass int, kind string) (json.RawMessage, bool, error) {
	records, err := Read(path)
	if err != nil {
		return nil, false, err
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Pass == pass && records[i].Kind == kind {
			return records[i].Decision, true, nil
		}
	}
	return nil, false, nil
}
