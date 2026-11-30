package fakebin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// factoryEnvironment is what the factory sets on every gh call.
var factoryEnvironment = []string{
	"GH_HOST=git.example.com",
	"GH_PROMPT_DISABLED=1",
	"GH_NO_UPDATE_NOTIFIER=1",
	"NO_COLOR=1",
}

type ghRun struct {
	stdout, stderr string
	exit           int
}

func runGH(t testing.TB, dir, stdin string, env []string, args ...string) ghRun {
	t.Helper()
	cmd := exec.Command("gh", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	run := ghRun{stdout: stdout.String(), stderr: stderr.String()}
	if exit, ok := err.(*exec.ExitError); ok {
		run.exit = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestFakeGHScripts(t *testing.T) {
	Build(t)
	GHScript(t, []GHRule{
		{Match: "pr list", Responses: []GHResponse{{Stdout: "first\n"}, {Stdout: "second\n", Stderr: "warn\n"}}},
		{Match: "pr view", Responses: []GHResponse{{Stderr: "boom\n", Exit: 1}}},
		{Match: "pr"},
	})
	dir := t.TempDir()
	for i, want := range []string{"first\n", "second\n", "second\n"} {
		if got := runGH(t, dir, "", factoryEnvironment, "pr", "list", "--state", "open"); got.stdout != want || got.exit != 0 {
			t.Errorf("pr list #%d = %+v, want %q", i, got, want)
		}
	}
	got := runGH(t, dir, "", factoryEnvironment, "pr", "view", "u")
	if got.exit != 1 || got.stderr != "boom\n" {
		t.Errorf("pr view = %+v", got)
	}
	// The first rule that matches wins: this one is not "pr list".
	if got := runGH(t, dir, "", factoryEnvironment, "pr", "edit"); got.exit != 0 || got.stdout != "" {
		t.Errorf("pr edit = %+v", got)
	}
}

func TestFakeGHCountsAcrossConcurrentProcesses(t *testing.T) {
	Build(t)
	var responses []GHResponse
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		responses = append(responses, GHResponse{Stdout: s})
	}
	GHScript(t, []GHRule{{Match: "x", Responses: responses}})
	var (
		mu   sync.Mutex
		outs []string
		wg   sync.WaitGroup
	)
	for range 5 {
		wg.Go(func() {
			got := runGH(t, t.TempDir(), "", factoryEnvironment, "x")
			mu.Lock()
			outs = append(outs, got.stdout)
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(outs)
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(outs, want) {
		t.Errorf("outputs = %v, want %v", outs, want)
	}
}

func TestFakeGHRecordsCalls(t *testing.T) {
	Build(t)
	GHScript(t, []GHRule{{Match: "pr create"}})
	dir := t.TempDir()
	body := filepath.Join(t.TempDir(), "body.md")
	writeFile(t, body, []byte("the body"))
	runGH(t, dir, "", factoryEnvironment, "pr", "create", "--body-file", body)

	calls := GHCalls(t)
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	c := calls[0]
	if want := []string{"pr", "create", "--body-file", body}; !slices.Equal(c.Args, want) {
		t.Errorf("args = %v, want %v", c.Args, want)
	}
	if got, want := evalDir(t, c.Dir), evalDir(t, dir); got != want {
		t.Errorf("dir = %s, want %s", got, want)
	}
	if c.BodyFile != "the body" || c.BodyFileMode != 0o600 {
		t.Errorf("body file = %q, mode %o", c.BodyFile, c.BodyFileMode)
	}
	if c.Env["GH_HOST"] != "git.example.com" || c.Env["NO_COLOR"] != "1" || c.Stdin != "" {
		t.Errorf("env %v, stdin %q", c.Env, c.Stdin)
	}
}

func TestFakeGHFailsLoudly(t *testing.T) {
	Build(t)
	GHScript(t, []GHRule{{Match: "pr list", Responses: []GHResponse{{Stdout: "fine"}}}})
	dir := t.TempDir()

	// Each promise the factory makes about the environment is enforced.
	for _, missing := range []string{"GH_HOST", "GH_PROMPT_DISABLED", "GH_NO_UPDATE_NOTIFIER", "NO_COLOR"} {
		var env []string
		for _, e := range factoryEnvironment {
			if !strings.HasPrefix(e, missing+"=") {
				env = append(env, e)
			}
		}
		// Variables the test process has itself must not hide the omission.
		env = append(env, missing+"=")
		got := runGH(t, dir, "", env, "pr", "list")
		if got.exit != 99 || !strings.Contains(got.stderr, missing) || got.stdout != "" {
			t.Errorf("without %s: %+v", missing, got)
		}
	}
	wrong := append(slices.Clone(factoryEnvironment), "GH_PROMPT_DISABLED=0")
	if got := runGH(t, dir, "", wrong, "pr", "list"); got.exit != 99 {
		t.Errorf("GH_PROMPT_DISABLED=0: %+v", got)
	}
	if got := runGH(t, dir, "input", factoryEnvironment, "pr", "list"); got.exit != 99 || !strings.Contains(got.stderr, "standard input") {
		t.Errorf("with stdin: %+v", got)
	}
	if got := runGH(t, dir, "", factoryEnvironment, "pr", "list"); got.exit != 0 || got.stdout != "fine" {
		t.Errorf("good call = %+v", got)
	}
}

func TestFakeGHFailsWithoutMatchingRule(t *testing.T) {
	Build(t)
	var rec *recorder
	t.Run("the test that scripts the fake", func(t *testing.T) {
		rec = &recorder{TB: t}
		GHScript(rec, []GHRule{{Match: "pr list"}})
		got := runGH(t, t.TempDir(), "", factoryEnvironment, "pr", "merge", "1")
		if got.exit != 99 || !strings.Contains(got.stderr, "no rule matches") || !strings.Contains(got.stderr, "pr merge 1") {
			t.Errorf("unknown call = %+v", got)
		}
	})
	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "pr merge 1") {
		t.Errorf("errors of the test = %q", rec.errors)
	}
}

func TestFakeGHRejectsMisspeltScript(t *testing.T) {
	Build(t)
	GHScript(t, nil)
	writeFile(t, os.Getenv(envGHScript), []byte(`[{"Match":"x","Responses":[{"Stdot":"y"}]}]`))
	got := runGH(t, t.TempDir(), "", factoryEnvironment, "x")
	if got.exit != 99 || !strings.Contains(got.stderr, "Stdot") {
		t.Errorf("got %+v", got)
	}
}

func TestVerifyCoversGH(t *testing.T) {
	dir := Build(t)
	if err := verify(dir, []string{"gh"}); err != nil {
		t.Fatalf("verify of the fake gh: %v", err)
	}
	decoys := t.TempDir()
	writeFile(t, filepath.Join(decoys, "gh"), []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(filepath.Join(decoys, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", decoys+string(os.PathListSeparator)+dir)
	if err := verify(dir, []string{"gh"}); err == nil {
		t.Error("a real gh earlier on PATH passed")
	}
}

func TestFakeGHNeedsScript(t *testing.T) {
	Build(t)
	t.Setenv(envGHScript, "")
	t.Setenv(envGHState, "")
	got := runGH(t, t.TempDir(), "", factoryEnvironment, "x")
	if got.exit != 99 || !strings.Contains(got.stderr, envGHScript) {
		t.Errorf("got %+v", got)
	}
}
