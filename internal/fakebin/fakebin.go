// Package fakebin builds the fake programs that tests put on PATH in place of
// the real bob (and, later, gh), and scripts what they answer.
//
// A test calls Build, then Script. Both use t.Setenv, so they cannot be used
// in a test that calls t.Parallel, or in its subtests.
package fakebin

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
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

// Rule answers the calls whose prompt contains Match. Its Responses are
// handed out in order, one per call, and the last one repeats. The first rule
// that matches wins, and a call that no rule matches fails with exit status
// 99. A rule without responses answers with an empty success.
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
	buildOnce sync.Once
	buildDir  string
	buildErr  error
)

// Build compiles the fakes once per test process, puts their directory at the
// front of PATH for t and returns it. The compiled programs are kept in the
// user's cache directory, named by a hash of their source, so that other test
// processes and later runs reuse them.
func Build(t testing.TB) (dir string) {
	t.Helper()
	buildOnce.Do(func() { buildDir, buildErr = build() })
	if buildErr != nil {
		t.Fatalf("building the fakes: %v", buildErr)
	}
	t.Setenv("PATH", buildDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return buildDir
}

// build compiles every program under this package's directory.
func build() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot find the source of fakebin")
	}
	src := filepath.Dir(file)
	entries, err := os.ReadDir(src)
	if err != nil {
		return "", err
	}
	// The hash covers the sources and the Go version, so that the cache never
	// holds a stale program.
	sum := sha256.New()
	fmt.Fprintln(sum, runtime.Version())
	var tools []string
	for _, e := range entries {
		code, err := os.ReadFile(filepath.Join(src, e.Name(), "main.go"))
		if err != nil {
			continue
		}
		tools = append(tools, e.Name())
		fmt.Fprintf(sum, "%s %d\n%s", e.Name(), len(code), code)
	}
	if len(tools) == 0 {
		return "", errors.New("no fakes found next to " + file)
	}
	hash := hex.EncodeToString(sum.Sum(nil))[:16]

	base, err := os.UserCacheDir()
	if err != nil {
		// No cache: build for this process only.
		dir, err := os.MkdirTemp("", "fakebin-")
		if err != nil {
			return "", err
		}
		return dir, compile(src, tools, dir)
	}
	root := filepath.Join(base, "bob-software-factory", "fakebin")
	final := filepath.Join(root, hash)
	if built(final, tools) {
		return final, nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, hash+".tmp-")
	if err != nil {
		return "", err
	}
	if err := compile(src, tools, tmp); err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	// Another process may have built it meanwhile; then its copy does.
	if err := os.Rename(tmp, final); err != nil {
		os.RemoveAll(tmp)
		if !built(final, tools) {
			return "", err
		}
	}
	return final, nil
}

func built(dir string, tools []string) bool {
	for _, tool := range tools {
		if _, err := os.Stat(filepath.Join(dir, tool)); err != nil {
			return false
		}
	}
	return true
}

func compile(src string, tools []string, dir string) error {
	for _, tool := range tools {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, tool), ".")
		cmd.Dir = filepath.Join(src, tool)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("go build %s: %w\n%s", tool, err, out)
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
	t.Setenv(envScript, script)
	t.Setenv(envState, t.TempDir())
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
