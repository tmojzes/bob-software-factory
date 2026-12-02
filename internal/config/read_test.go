package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestParseFileNamesOnlyThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "factory.yml")
	for _, src := range []string{"checks: [\n", "language: go\nchecks: [x]\nbogus: 1\n", "language: go\nbase: main\n", "checks: [x]\n"} {
		_, err := ParseFile(path, []byte(src))
		if err == nil || strings.Count(err.Error(), path) != 1 || strings.Contains(err.Error(), Filename) {
			t.Errorf("ParseFile(%q): err = %v, want one naming %s once and not %s", src, err, path, Filename)
		}
	}
	// The repo's file is named as before.
	if _, err := Parse([]byte("checks: [\n")); err == nil || !strings.HasPrefix(err.Error(), Filename+": ") {
		t.Errorf("Parse: err = %v", err)
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(at(name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, at(name)); err != nil {
			t.Fatal(err)
		}
	}
	write("file", "content")
	link("file", "link")
	if err := os.Mkdir(at("dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	link("dir", "dirlink")
	write("dir/file", "inside")
	link("nowhere", "broken")
	write("large", strings.Repeat("x", MaxFile+1))
	write("full", strings.Repeat("x", MaxFile))
	if err := syscall.Mkfifo(at("fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, want string
		absent     bool
	}{
		{name: "file", want: "content"},
		{name: "link", want: "content"},
		{name: "dirlink/file", want: "inside"},
		{name: "none", absent: true},
		{name: "dir/none", absent: true},
		{name: "none/none", absent: true},
	} {
		data, found, err := ReadFile(at(c.name))
		if err != nil || found == c.absent || string(data) != c.want {
			t.Errorf("ReadFile(%s) = %q, %v, %v", c.name, data, found, err)
		}
	}
	if data, found, err := ReadFile(at("full")); err != nil || !found || len(data) != MaxFile {
		t.Errorf("ReadFile(full) = %d bytes, %v, %v", len(data), found, err)
	}
	for name, names := range map[string]string{
		"broken":      "broken",
		"broken/file": "broken",
		"dir":         "dir",
		"large":       "large",
		"fifo":        "fifo",
	} {
		data, found, err := ReadFile(at(name))
		if err == nil || found || data != nil || !strings.Contains(err.Error(), at(names)) || errors.Is(err, os.ErrNotExist) {
			t.Errorf("ReadFile(%s) = %q, %v, %v; want an error naming %s", name, data, found, err, at(names))
		}
	}
}
