// Package check runs a repo's own gates (build, tests, lint) and records
// what happened. A gate that could not run is never reported as a pass.
package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

const (
	dirPerm  = 0o700
	filePerm = 0o600

	resultsFile = "checks.json"

	// tailLines is how many lines of a failed gate's output Report shows.
	tailLines = 200
	// tailBytes bounds what Report reads from the end of a log, so that a
	// huge log, or one huge line, costs little.
	tailBytes = 128 << 10
)

// Outcome is what one gate did. ExitCode is -1 when a signal ended it.
type Outcome struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exitCode"`
	// Duration is in nanoseconds in checks.json.
	Duration time.Duration `json:"duration"`
	// OutputPath is the log of standard output and standard error together.
	OutputPath string `json:"outputPath"`
	TimedOut   bool   `json:"timedOut"`
}

// Passed reports whether the gate ran to an exit code of 0 in time.
func (o Outcome) Passed() bool { return o.ExitCode == 0 && !o.TimedOut }

var staleLog = regexp.MustCompile(`^[0-9]+\.log$`)

// Run runs each command with sh -c in dir, one after another, each with its
// own timeout. The combined output of the nth goes to <outDir>/<n>.log as it
// arrives, and the outcomes so far go to <outDir>/checks.json after every
// gate. The environment is inherited, but for the key for Bob.
//
// A failing gate, a timeout and a signal each end up in the Outcome, and
// the next gate still runs. A cancelled ctx stops the run: the error wraps
// ctx's error, and the outcomes are those of the gates that had finished.
// So does anything that stops a gate from being run or recorded.
func Run(ctx context.Context, dir string, commands []string, outDir, pidFile string, timeout time.Duration) ([]Outcome, error) {
	if len(commands) == 0 {
		return nil, errors.New("no gates to run")
	}
	for i, c := range commands {
		// sh -c "" succeeds without checking anything.
		if strings.TrimSpace(c) == "" {
			return nil, fmt.Errorf("gate %d is empty", i+1)
		}
	}
	if timeout <= 0 {
		return nil, errors.New("no timeout given for the gates")
	}
	if err := os.MkdirAll(outDir, dirPerm); err != nil {
		return nil, err
	}
	if err := removeStale(outDir); err != nil {
		return nil, err
	}

	outcomes := make([]Outcome, 0, len(commands))
	for i, command := range commands {
		n := i + 1
		if err := ctx.Err(); err != nil {
			return outcomes, fmt.Errorf("stopped before gate %d (%s): %w", n, command, err)
		}
		o, err := runOne(ctx, dir, command, filepath.Join(outDir, fmt.Sprintf("%d.log", n)), pidFile, timeout)
		if err != nil {
			return outcomes, fmt.Errorf("gate %d (%s): %w", n, command, err)
		}
		outcomes = append(outcomes, o)
		if err := save(filepath.Join(outDir, resultsFile), outcomes); err != nil {
			return outcomes, err
		}
	}
	return outcomes, nil
}

// removeStale deletes what an earlier run left in outDir under the names
// this one writes, so that nothing of it passes for this run's.
func removeStale(outDir string) error {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if staleLog.MatchString(name) || name == resultsFile || name == resultsFile+".tmp" {
			if err := os.Remove(filepath.Join(outDir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func runOne(ctx context.Context, dir, command, logPath, pidFile string, timeout time.Duration) (Outcome, error) {
	// The log is new: stale files are gone, and O_EXCL refuses to follow
	// anything planted since.
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return Outcome{}, err
	}
	// proc offers only standard output live, so the shell merges standard
	// error into it first. The semicolon keeps line numbers in the shell's
	// messages as the command's own.
	res, err := proc.Run(ctx, proc.Cmd{
		Dir:     dir,
		Args:    []string{"sh", "-c", "exec 2>&1; " + command},
		Stdout:  log,
		Timeout: timeout,
		PIDFile: pidFile,
	})
	closeErr := log.Close()

	if err != nil && ctx.Err() != nil {
		// The run was cut short; that is no verdict on this gate, whether
		// proc calls it a cancel or, for a deadline, a timeout.
		if !errors.Is(err, ctx.Err()) {
			err = errors.Join(ctx.Err(), err)
		}
		return Outcome{}, err
	}
	timedOut, err := splitTimeout(err)
	if err = errors.Join(err, closeErr); err != nil {
		return Outcome{}, err
	}
	return Outcome{
		Command:    command,
		ExitCode:   res.ExitCode,
		Duration:   res.Duration,
		OutputPath: logPath,
		TimedOut:   timedOut,
	}, nil
}

// splitTimeout separates proc's timeout from whatever else went wrong. A
// timeout is a result; the rest is not.
func splitTimeout(err error) (timedOut bool, rest error) {
	if err == nil {
		return false, nil
	}
	members := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		members = j.Unwrap()
	}
	var others []error
	for _, m := range members {
		if errors.Is(m, proc.ErrTimeout) {
			timedOut = true
		} else {
			others = append(others, m)
		}
	}
	return timedOut, errors.Join(others...)
}

// save replaces path with the outcomes in one step, so that a crash leaves
// either the old or the new file.
func save(path string, outcomes []Outcome) error {
	b, err := json.MarshalIndent(outcomes, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), filePerm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Report describes outcomes in Markdown: a line per gate, then the last
// lines of the output of each one that failed.
func Report(outcomes []Outcome) string { return ReportAside(outcomes, nil) }

// ReportAside is Report for a job that need not pass the gates in aside, by
// command. Their lines say "not this task", and their output is left out.
func ReportAside(outcomes []Outcome, aside map[string]bool) string {
	if len(outcomes) == 0 {
		return "No gates ran.\n"
	}
	var b strings.Builder
	b.WriteString("## Gates\n\n")
	for _, o := range outcomes {
		status, how := "PASS", fmt.Sprintf("exit %d", o.ExitCode)
		if !o.Passed() {
			status = "FAIL"
		}
		switch {
		case o.TimedOut:
			how = "timed out"
		case o.ExitCode < 0:
			how = "killed by a signal"
		}
		mark := ""
		if aside[o.Command] {
			mark = ", not this task"
		}
		fmt.Fprintf(&b, "- %s %s (%s, %s)%s\n", status, codeSpan(oneLine(o.Command)), how, o.Duration.Round(time.Millisecond), mark)
	}
	for _, o := range outcomes {
		if o.Passed() || aside[o.Command] {
			continue
		}
		fmt.Fprintf(&b, "\n### Failed: %s\n\n", codeSpan(oneLine(o.Command)))
		text, cut, err := tail(o.OutputPath)
		switch {
		case err != nil:
			fmt.Fprintf(&b, "The output cannot be read (%s).\n", printable(err.Error()))
		case text == "":
			b.WriteString("The gate wrote no output.\n")
		default:
			what := "Output"
			if cut {
				what = fmt.Sprintf("The end of the output (last %d lines at most)", tailLines)
			}
			fmt.Fprintf(&b, "%s, in full at %s:\n\n", what, codeSpan(printable(o.OutputPath)))
			f := strings.Repeat("`", max(3, longestRun(text, '`')+1))
			fmt.Fprintf(&b, "%s\n%s\n%s\n", f, text, f)
		}
	}
	return b.String()
}

// Tail is the end of an outcome's output, as Report shows it: the last lines,
// printable. cut says that something earlier is left out.
func Tail(o Outcome) (text string, cut bool, err error) { return tail(o.OutputPath) }

// tail returns the last tailLines lines of the file, printable, reading no
// more than tailBytes from its end. cut says that something earlier is left
// out.
func tail(path string) (text string, cut bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	start := max(0, fi.Size()-tailBytes)
	buf, err := io.ReadAll(io.NewSectionReader(f, start, fi.Size()-start))
	if err != nil {
		return "", false, err
	}
	s := strings.TrimRight(printable(string(buf)), "\n")
	cut = start > 0
	end := len(s)
	for range tailLines {
		i := strings.LastIndexByte(s[:end], '\n')
		if i < 0 {
			return s, cut, nil
		}
		end = i
	}
	return s[end+1:], true, nil
}

// printable replaces what would break or hide the text in Markdown: invalid
// UTF-8, NUL and the other control characters but newline and tab.
func printable(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '\uFFFD'
		}
		return r
	}, s)
}

// oneLine puts a command, which may span lines, on one.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// codeSpan quotes s as inline code, whatever backticks it holds.
func codeSpan(s string) string {
	d := strings.Repeat("`", longestRun(s, '`')+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return d + s + d
}

func longestRun(s string, c rune) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == c {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}
