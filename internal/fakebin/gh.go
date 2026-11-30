package fakebin

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// These must match the constants in gh/main.go.
const (
	envGHScript = "FAKEBIN_GH_SCRIPT"
	envGHState  = "FAKEBIN_GH_STATE"
)

// GHRule answers the calls of the fake gh whose arguments, joined by single
// spaces, contain Match. Its Responses are handed out in order, one per call,
// and the last one repeats. The first rule that matches wins, and a call that
// no rule matches fails with exit status 99 and makes the test that scripted
// the fake fail. A rule without responses answers with an empty success.
//
// The fake also fails with status 99, after recording the call, when
// GH_PROMPT_DISABLED, GH_NO_UPDATE_NOTIFIER and NO_COLOR are not 1, when
// GH_HOST is empty, or when it is given standard input.
type GHRule struct {
	Match     string
	Responses []GHResponse
}

// GHResponse is one answer of the fake gh.
type GHResponse struct {
	Stdout, Stderr string
	Exit           int
}

// GHCall is what one run of the fake gh was given.
type GHCall struct {
	Args []string
	Dir  string
	// Env holds GH_PROMPT_DISABLED, GH_NO_UPDATE_NOTIFIER, NO_COLOR and
	// GH_HOST as the call saw them. Nothing else of the environment is kept.
	Env   map[string]string
	Stdin string
	// BodyFile is what the file named by --body-file held during the call,
	// and BodyFileMode its permission bits.
	BodyFile     string
	BodyFileMode os.FileMode
}

// GHScript makes the fake gh follow rules in t, and starts a fresh record of
// its calls. Call Build first.
func GHScript(t testing.TB, rules []GHRule) {
	t.Helper()
	b, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "gh-script.json")
	if err := os.WriteFile(script, b, 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv(envGHScript, script)
	t.Setenv(envGHState, state)
	reportUnmatched(t, "gh", state)
}

// GHCalls returns the calls the fake gh has received in t, in the order it
// recorded them. Call it after the fake has ended.
func GHCalls(t testing.TB) []GHCall {
	t.Helper()
	state := os.Getenv(envGHState)
	if state == "" {
		t.Fatal("fakebin.GHCalls: no fakebin.GHScript in this test")
	}
	f, err := os.Open(filepath.Join(state, "calls.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []GHCall
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var c GHCall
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
