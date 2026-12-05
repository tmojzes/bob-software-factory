package fakebin

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t testing.TB, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func evalDir(t testing.TB, dir string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// recorder is a testing.TB that keeps the errors instead of failing.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestMain(m *testing.M) { os.Exit(Run(m)) }

// resolvesInside fails the test unless the gh that PATH finds is the fake
// in dir.
func resolvesInside(t testing.TB, dir string) {
	t.Helper()
	found, err := exec.LookPath("gh")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := evalDir(t, filepath.Dir(found)), evalDir(t, dir); got != want {
		t.Fatalf("gh resolves to %s, want the fake in %s", found, dir)
	}
}

func TestBuildDoesNotDependOnHome(t *testing.T) {
	var first string
	t.Run("first test points HOME and the caches elsewhere", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		first = Build(t)
		resolvesInside(t, first)
	})
	// HOME is back, and the temporary directory the first test used is gone.
	second := Build(t)
	if second != first {
		t.Errorf("Build gave %s, then %s", first, second)
	}
	resolvesInside(t, second)
}

func TestBuildRebuildsWhatWentMissing(t *testing.T) {
	dir := Build(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if again := Build(t); again != dir {
		t.Fatalf("Build gave %s, then %s", dir, again)
	}
	resolvesInside(t, dir)
	// Not just present: it must run.
	GHScript(t, []GHRule{{Match: "pr", Responses: []GHResponse{{Stdout: "rebuilt\n"}}}})
	if got := runGH(t, t.TempDir(), "", factoryEnvironment, "pr", "list"); got.stdout != "rebuilt\n" {
		t.Errorf("stdout = %q", got.stdout)
	}

	if err := os.Remove(filepath.Join(dir, "gh")); err != nil {
		t.Fatal(err)
	}
	Build(t)
	resolvesInside(t, dir)
}

func TestBuildIsNotShadowedByAnotherGH(t *testing.T) {
	decoys := t.TempDir()
	writeFile(t, filepath.Join(decoys, "gh"), []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(filepath.Join(decoys, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", decoys)
	resolvesInside(t, Build(t))
}

func TestVerifyNamesWhatIsWrong(t *testing.T) {
	dir := Build(t)
	if err := verify(dir, []string{"gh"}); err != nil {
		t.Fatalf("verify of the built fakes: %v", err)
	}
	if err := verify(t.TempDir(), []string{"gh"}); err == nil {
		t.Error("an empty directory passed")
	}
	if err := verify(dir, []string{"gh", "nosuchfake"}); err == nil || !strings.Contains(err.Error(), "nosuchfake") {
		t.Errorf("a missing program passed: %v", err)
	}
	// PATH that does not lead to the fakes first.
	t.Setenv("PATH", t.TempDir())
	if err := verify(dir, []string{"gh"}); err == nil {
		t.Error("PATH without the fakes passed")
	}
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "gh"), []byte("#!/bin/sh\n"))
	if err := os.Chmod(filepath.Join(other, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", other+string(os.PathListSeparator)+dir)
	if err := verify(dir, []string{"gh"}); err == nil {
		t.Error("a gh earlier on PATH passed")
	}
}
