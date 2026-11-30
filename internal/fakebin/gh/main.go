// Command gh is a scriptable stand-in for the GitHub CLI, for tests. It reads
// a script of rules (see internal/fakebin), records every call and fails
// loudly, with exit status 99 and a message on stderr, whenever it cannot do
// what the test asked for: no rule matches, or the caller did not set up its
// environment the way the factory promises to (no prompts, no colour, no
// update check, the host named, nothing on standard input).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The environment variables that tell the fake where its script and its state
// are. internal/fakebin sets them.
const (
	envScript = "FAKEBIN_GH_SCRIPT"
	envState  = "FAKEBIN_GH_STATE"
)

// These mirror fakebin.GHRule, fakebin.GHResponse and fakebin.GHCall. The
// script is decoded strictly, so a field that only one side knows is an error.
type rule struct {
	Match     string
	Responses []response
}

type response struct {
	Stdout, Stderr string
	Exit           int
}

type call struct {
	Args []string
	Dir  string
	// Env holds the variables the factory sets for every call.
	Env   map[string]string
	Stdin string
	// BodyFile is what the file named by --body-file held while the fake ran.
	BodyFile     string
	BodyFileMode uint32
}

// factoryEnv are the variables every call must carry, with the values the
// factory promises. GH_HOST only has to be set.
var factoryEnv = map[string]string{
	"GH_PROMPT_DISABLED":    "1",
	"GH_NO_UPDATE_NOTIFIER": "1",
	"NO_COLOR":              "1",
	"GH_HOST":               "",
}

const exitFake = 99

// unmatchedFile is where calls that no rule matches are recorded, for the
// test that scripted the fake.
const unmatchedFile = "unmatched"

func main() {
	code, err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake gh:", err)
		code = exitFake
	}
	os.Exit(code)
}

func run() (int, error) {
	state, scriptPath := os.Getenv(envState), os.Getenv(envScript)
	if state == "" || scriptPath == "" {
		return 0, fmt.Errorf("%s and %s must be set (fakebin.GHScript does that)", envScript, envState)
	}
	rules, err := loadScript(scriptPath)
	if err != nil {
		return 0, err
	}
	dir, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	stdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 0, err
	}
	c := call{Args: os.Args[1:], Dir: dir, Env: map[string]string{}, Stdin: string(stdin)}
	for name := range factoryEnv {
		c.Env[name] = os.Getenv(name)
	}
	readBodyFile(&c)

	resp, err := begin(state, rules, c)
	if err != nil {
		return 0, err
	}
	if err := checkEnv(c); err != nil {
		return 0, err
	}
	fmt.Fprint(os.Stdout, resp.Stdout)
	fmt.Fprint(os.Stderr, resp.Stderr)
	return resp.Exit, nil
}

func checkEnv(c call) error {
	for name, want := range factoryEnv {
		got := c.Env[name]
		if got == "" || (want != "" && got != want) {
			return fmt.Errorf("%s is %q, the factory sets it to %q", name, got, want)
		}
	}
	if c.Stdin != "" {
		return errors.New("standard input must be closed, but the call was given input")
	}
	return nil
}

// readBodyFile records the file that --body-file names, since the caller
// removes it as soon as gh returns.
func readBodyFile(c *call) {
	for i, a := range c.Args {
		if a != "--body-file" || i+1 >= len(c.Args) {
			continue
		}
		path := c.Args[i+1]
		if fi, err := os.Stat(path); err == nil {
			c.BodyFileMode = uint32(fi.Mode().Perm())
		}
		if b, err := os.ReadFile(path); err == nil {
			c.BodyFile = string(b)
		}
	}
}

func loadScript(path string) ([]rule, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rules []rule
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rules); err != nil {
		return nil, fmt.Errorf("script %s: %w", path, err)
	}
	return rules, nil
}

// begin records the call and picks the response, under one lock so that
// concurrent fakes count correctly. A rule matches when its Match is a
// substring of the arguments joined by single spaces.
func begin(state string, rules []rule, c call) (response, error) {
	unlock, err := lock(filepath.Join(state, "lock"))
	if err != nil {
		return response{}, err
	}
	defer unlock()

	if err := appendJSON(filepath.Join(state, "calls.jsonl"), c); err != nil {
		return response{}, err
	}
	joined := strings.Join(c.Args, " ")
	for i, r := range rules {
		if !strings.Contains(joined, r.Match) {
			continue
		}
		responses := r.Responses
		if len(responses) == 0 {
			responses = []response{{}}
		}
		n, err := bump(filepath.Join(state, fmt.Sprintf("rule-%d", i)))
		if err != nil {
			return response{}, err
		}
		return responses[min(n, len(responses)-1)], nil
	}
	if err := appendJSON(filepath.Join(state, unmatchedFile), joined); err != nil {
		return response{}, err
	}
	return response{}, fmt.Errorf("no rule matches the call %q", joined)
}

func lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing releases the lock
}

// bump returns the number in the file, then stores one more. A missing file
// counts as 0. The caller holds the lock.
func bump(path string) (int, error) {
	var n int
	b, err := os.ReadFile(path)
	if err == nil {
		n, err = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return n, os.WriteFile(path, []byte(strconv.Itoa(n+1)), 0o600)
}

func appendJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}
