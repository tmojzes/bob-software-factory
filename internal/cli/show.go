package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// maxShown is how many bytes of a file are shown: its end, if it has more.
const maxShown = 64 << 10

func (a *app) show(ctx context.Context, args []string) error {
	return a.onJob(ctx, "show", args[0], func(e *engine.Engine, id int) error {
		j, err := e.Store.Get(id)
		if err != nil {
			return fmt.Errorf("job %d: %w", id, err)
		}
		dir := e.Store.Dir(id)
		if _, err := os.Stat(filepath.Join(dir, "spec.md")); errors.Is(err, fs.ErrNotExist) {
			a.stdout.printf("job %d has no spec yet: `factory spec` writes it. The feature is:\n\n%s\n\n", id, j.Feature)
		}
		files, err := readable(dir)
		if err != nil {
			return fmt.Errorf("job %d: %w", id, err)
		}
		for _, path := range files {
			if err := a.print(path); err != nil {
				return fmt.Errorf("job %d: %w", id, err)
			}
		}
		a.stdout.printf("job %d (%s): %s, round %d, cost %d tokens\n", id, job.Title(j.Feature), j.Stage, j.Round, j.Cost)
		if j.PRURL != "" {
			a.stdout.printf("PR: %s\n", j.PRURL)
		}
		a.stdout.printf("all files: %s\n", dir)
		// The job was shown, so not being able to name the config is no failure.
		if name, err := e.ConfigName(ctx); err != nil {
			a.stdout.printf("config: unknown (%s)\n", clip(oneLine(err.Error()), maxCause))
		} else {
			a.stdout.printf("config: %s\n", name)
		}
		return nil
	})
}

// readable are the files of a job that are made to be read: the spec, why it
// is stuck, and then by round what the builder said, what was found, the
// checks and the reviews. The logs of Bob are not.
func readable(dir string) ([]string, error) {
	files := []string{filepath.Join(dir, "spec.md"), filepath.Join(dir, "stuck.md")}
	rounds, err := list(filepath.Join(dir, "rounds"), "*")
	if err != nil {
		return nil, err
	}
	for _, round := range rounds {
		files = append(files, filepath.Join(round, "build.md"), filepath.Join(round, "findings.md"), filepath.Join(round, "checks", "checks.json"))
		for _, in := range [][2]string{{filepath.Join(round, "checks"), "*.log"}, {round, "review-*.md"}} {
			found, err := list(in[0], in[1])
			if err != nil {
				return nil, err
			}
			files = append(files, found...)
		}
	}
	return files, nil
}

// list returns what is in a directory under names that match, so that 10
// comes after 9. The directory may not be there.
func list(dir, pattern string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if ok, _ := filepath.Match(pattern, e.Name()); ok {
			names = append(names, e.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(len(digits(a))-len(digits(b)), strings.Compare(digits(a), digits(b)), strings.Compare(a, b))
	})
	for i, name := range names {
		names[i] = filepath.Join(dir, name)
	}
	return names, nil
}

// digits is the number that a name starts with, as text.
func digits(name string) string {
	return name[:len(name)-len(strings.TrimLeft(name, "0123456789"))]
}

// print prints a file under its path, if there is such a file.
func (a *app) print(path string) error {
	// Opening a pipe would wait for who writes to it.
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // removed just now
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil {
		return err
	}
	start := max(0, info.Size()-maxShown)
	text, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return err
	}
	a.stdout.printf("==> %s\n", path)
	if start > 0 {
		text = fromLineStart(text)
		a.stdout.printf("(only the end: the last %d of %d bytes. All of it is in %s)\n", len(text), info.Size(), path)
	}
	a.stdout.printf("\n%s\n\n", bytes.TrimRight(text, "\n"))
	return nil
}

// fromLineStart is what remains of the end of a file without its first line,
// which may be cut off, or without part of a character if there is no other.
func fromLineStart(text []byte) []byte {
	if _, rest, _ := bytes.Cut(text, []byte("\n")); len(bytes.TrimSpace(rest)) > 0 {
		return rest
	}
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}
