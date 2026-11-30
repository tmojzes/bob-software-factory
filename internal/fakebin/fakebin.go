// Package fakebin builds the fake programs that tests put on PATH in place of
// the real bob and gh, and scripts what they answer.
//
// A test calls Build, then Script. Both use t.Setenv, so they cannot be used
// in a test that calls t.Parallel, or in its subtests.
package fakebin

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// These must match the constants in bob/main.go.
const (
	envScript = "FAKEBIN_SCRIPT"
	envState  = "FAKEBIN_STATE"
)

// unmatchedFile is where a fake records, in its state directory, the calls
// that no rule matched. It must match the constant in both main.go files.
const unmatchedFile = "unmatched"

// Rule answers the calls whose prompt contains Match. Its Responses are
// handed out in order, one per call, and the last one repeats. The first rule
// that matches wins, and a call that no rule matches fails with exit status
// 99 and makes the test that scripted the fake fail. A rule without responses
// answers with an empty success.
type Rule struct {
	Match     string
	Responses []Response
}

// Response is one answer of the fake bob.
type Response struct {
	// Sh is a shell script that runs in the call's directory before the
	// answer, as one of Bob's tool calls. Its output is the tool's output,
	// and a script that fails makes the fake fail. A job it leaves running in
	// the background stays in the fake's process group.
	Sh string
	// Final is the final text of the answer.
	Final string
	// Stderr is written to standard error after the events.
	Stderr string
	// Cost is the cost of this call. On --resume the result reports it added
	// to the task's cost so far.
	Cost float64
	// Exit is the exit status.
	Exit int
	// Sleep is how long the fake waits after its tool call and before the
	// final text.
	Sleep time.Duration
	// ErrorEvent is the message of an `error` event with severity error,
	// emitted before the result.
	ErrorEvent string
	// NoResult leaves out the result event.
	NoResult bool
	// Status is the status of the result event. The default is "success".
	Status string
}

// Call is what one run of the fake bob was given: its arguments (without the
// program name), its working directory and its prompt.
type Call struct {
	Args        []string
	Dir, Prompt string
}

var (
	buildMu sync.Mutex
	// buildDir is where the fakes are, once there is one. It is chosen once
	// per process and kept, so that it does not move with TMPDIR or HOME.
	buildDir string
)

// Build compiles the fakes once per test process, puts their directory at the
// front of PATH for t and returns it. It checks, on every call and for every
// program in this package, that the program is there and that PATH finds it
// first, so a test can never run the real bob or gh; whatever went missing is
// compiled again.
//
// The directory is removed by Run, so the TestMain of a package that uses
// Build should be `os.Exit(fakebin.Run(m))`. Without it the directory stays
// in the temporary directory.
func Build(t testing.TB) (dir string) {
	t.Helper()
	dir, err := ensureBuilt()
	if err != nil {
		t.Fatalf("building the fakes: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	tools, err := programs()
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(dir, tools); err != nil {
		t.Fatalf("the fakes are not in use: %v", err)
	}
	return dir
}

// Run runs the tests of m, then removes the directory of the fakes, and
// returns the exit status for os.Exit.
func Run(m *testing.M) int {
	code := m.Run()
	buildMu.Lock()
	defer buildMu.Unlock()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	return code
}

// sourceDir is the directory of this package's source, where the fakes live.
func sourceDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot find the source of fakebin")
	}
	return filepath.Dir(file), nil
}

// programs lists the fakes: every directory next to this file with a main.go.
func programs() ([]string, error) {
	src, err := sourceDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	var tools []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(src, e.Name(), "main.go")); err == nil {
			tools = append(tools, e.Name())
		}
	}
	if len(tools) == 0 {
		return nil, errors.New("no fakes found in " + src)
	}
	return tools, nil
}

// ensureBuilt compiles each fake that is not in buildDir, creating the
// directory first if there is none.
func ensureBuilt() (string, error) {
	buildMu.Lock()
	defer buildMu.Unlock()
	src, err := sourceDir()
	if err != nil {
		return "", err
	}
	tools, err := programs()
	if err != nil {
		return "", err
	}
	if buildDir == "" {
		if buildDir, err = os.MkdirTemp("", "fakebin-"); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		return "", err
	}
	for _, tool := range tools {
		if usable(filepath.Join(buildDir, tool)) == nil {
			continue
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(buildDir, tool), ".")
		cmd.Dir = filepath.Join(src, tool)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("go build %s: %w\n%s", tool, err, out)
		}
	}
	return buildDir, nil
}

// usable checks that path is a program that can be run.
func usable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o100 == 0 {
		return fmt.Errorf("%s is not an executable file", path)
	}
	return nil
}

// verify checks that every tool is in dir and that the program PATH finds
// under its name is that one.
func verify(dir string, tools []string) error {
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for _, tool := range tools {
		if err := usable(filepath.Join(dir, tool)); err != nil {
			return fmt.Errorf("fake %s: %w", tool, err)
		}
		found, err := exec.LookPath(tool)
		if err != nil {
			return fmt.Errorf("PATH does not lead to the fake %s: %w", tool, err)
		}
		got, err := filepath.EvalSymlinks(filepath.Dir(found))
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("PATH finds %s, not the fake in %s", found, dir)
		}
	}
	return nil
}

// Script makes the fake bob follow rules in t, and starts a fresh record of
// its calls. Call Build first.
func Script(t testing.TB, rules []Rule) {
	t.Helper()
	b, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(script, b, 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv(envScript, script)
	t.Setenv(envState, state)
	reportUnmatched(t, "bob", state)
}

// reportUnmatched makes t fail at its end if the fake recorded a call that no
// rule matched: to its caller that looks like any failure of the program, so
// a test that expects one would pass by accident.
func reportUnmatched(t testing.TB, tool, state string) {
	t.Helper()
	t.Cleanup(func() {
		b, err := os.ReadFile(filepath.Join(state, unmatchedFile))
		if err == nil {
			t.Errorf("no rule of the fake %s matches:\n%s", tool, b)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fake %s: %v", tool, err)
		}
	})
}

// Calls returns the calls the fake bob has received in t, in the order it
// recorded them. Call it after the fake has ended.
func Calls(t testing.TB) []Call {
	t.Helper()
	state := os.Getenv(envState)
	if state == "" {
		t.Fatal("fakebin.Calls: no fakebin.Script in this test")
	}
	f, err := os.Open(filepath.Join(state, "calls.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []Call
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var c Call
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return calls
}
