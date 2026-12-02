package review

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
)

// owner makes a bare origin and a checkout of it, commits files to origin's
// main branch and returns the checkout.
func owner(t *testing.T, files map[string]string) gitx.Owner {
	t.Helper()
	root := t.TempDir()
	config := filepath.Join(root, "gitconfig")
	write(t, config, "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n")
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_SYSTEM", config)
	origin := filepath.Join(root, "origin.git")
	dir := filepath.Join(root, "owner")
	git(t, root, "init", "--quiet", "--bare", origin)
	git(t, root, "clone", "--quiet", origin, dir)
	write(t, filepath.Join(dir, "README.md"), "hello\n")
	for name, content := range files {
		write(t, filepath.Join(dir, name), content)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", "init")
	git(t, dir, "push", "--quiet", "origin", "HEAD:main")
	git(t, dir, "fetch", "--quiet", "origin")
	return gitx.Owner{Dir: dir}
}

// head is the commit of origin's main branch.
func head(t *testing.T, o gitx.Owner) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "origin/main")
	cmd.Dir = o.Dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadBuiltins(t *testing.T) {
	o := owner(t, nil)
	got, err := Load(t.Context(), AtCommit(o, head(t, o)), config.Go, []string{"spec", "concurrency", "security"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d reviewers, want 3", len(got))
	}
	for i, name := range []string{"spec", "concurrency", "security"} {
		if got[i].Name != name {
			t.Errorf("reviewer %d is %q, want %q", i, got[i].Name, name)
		}
		if strings.TrimSpace(got[i].Instructions) == "" {
			t.Errorf("%s has no instructions", name)
		}
	}
	for name, want := range map[string]string{
		"spec":        "only confirm",
		"concurrency": "goroutine",
		"security":    "Secrets",
	} {
		for _, r := range got {
			if r.Name == name && !strings.Contains(r.Instructions, want) {
				t.Errorf("%s instructions lack %q", name, want)
			}
		}
	}
}

func TestBuiltinsAskForEvidenceAndSayWhatIsNotAFinding(t *testing.T) {
	o := owner(t, nil)
	for _, language := range []string{config.Go, config.JavaScript} {
		got, err := Load(t.Context(), AtCommit(o, head(t, o)), language, []string{"spec", "concurrency", "security"})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			for _, want := range []string{"file:line", "CHANGES", "style", "taste", "VERDICT: PASS", "VERDICT: CHANGES"} {
				if !strings.Contains(r.Instructions, want) {
					t.Errorf("%s %s instructions lack %q", language, r.Name, want)
				}
			}
		}
	}
}

func TestBuiltinReviewersPerLanguage(t *testing.T) {
	o := owner(t, nil)
	names := []string{"spec", "concurrency", "security"}
	byLanguage := map[string][]Reviewer{}
	for _, language := range []string{config.Go, config.JavaScript} {
		got, err := Load(t.Context(), AtCommit(o, head(t, o)), language, names)
		if err != nil {
			t.Fatalf("%s: %v", language, err)
		}
		for i, name := range names {
			if got[i].Name != name || strings.TrimSpace(got[i].Instructions) == "" {
				t.Errorf("%s reviewer %d = %+v, want %s with instructions", language, i, got[i], name)
			}
		}
		byLanguage[language] = got
	}
	goes, js := byLanguage[config.Go], byLanguage[config.JavaScript]
	if goes[0].Instructions != js[0].Instructions {
		t.Error("spec differs between the languages, want the same text")
	}
	for i := 1; i < 3; i++ {
		if goes[i].Instructions == js[i].Instructions {
			t.Errorf("%s is the same for both languages", names[i])
		}
	}

	// The Go texts are those from before there were languages.
	for i, want := range []string{
		"4549471ea868ba106a3e52dbb75fdf3627a58ad46cfa766a84e370eab4c53cff",
		"e705402efc2fe13d29acf56df7252d4630ffe8a860ef0345b842d1714e75f8df",
		"974879b77e0cf11877ed20c30caec340b2726b60100fd1a8f42b2056ef9ddfca",
	} {
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(goes[i].Instructions))); got != want {
			t.Errorf("go %s has changed: sha256 %s, want %s", names[i], got, want)
		}
	}
	for name, wants := range map[int][]string{
		1: {"promise", "await", "event loop", "AbortSignal", "fetch", "timers", "listeners", "streams", "backpressure", "child process",
			"Polling", "upper bound", "Shared state across await"},
		2: {"Secrets", "child_process", "path traversal", "prototype pollution", "eval", "Function", "install scripts", "Permissions",
			"request forgery", "SQL", "NoSQL", "templates", "injection", "unbounded reads", "memory growth", "URL, query, template",
			"lifecycle scripts", "prepare", "overrides", "resolutions", "patches", "a tool the checks run",
			"a bin of the root package.json", "file:, link:, portal:, exec: and git dependencies", "node_modules"},
	} {
		for _, want := range wants {
			if !strings.Contains(js[name].Instructions, want) {
				t.Errorf("javascript %s lacks %q", names[name], want)
			}
		}
		if strings.Contains(js[name].Instructions, "goroutine") || strings.Contains(js[name].Instructions, "Go backend") {
			t.Errorf("javascript %s talks of Go", names[name])
		}
	}

	// A file still replaces the built-in.
	o = owner(t, map[string]string{".factory/reviewers/spec.md": "Only check spelling.\n"})
	got, err := Load(t.Context(), AtCommit(o, head(t, o)), config.JavaScript, names)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Instructions != "Only check spelling.\n" || got[1].Instructions != js[1].Instructions {
		t.Errorf("got %+v, want the repo's spec and the built-in concurrency", got[:2])
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "security.md"), "Check the keys.\n")
	got, err = Load(t.Context(), InDir(dir), config.JavaScript, names)
	if err != nil {
		t.Fatal(err)
	}
	if got[2].Instructions != "Check the keys.\n" || got[1].Instructions != js[1].Instructions {
		t.Errorf("got %+v, want the local security and the built-in concurrency", got[1:])
	}

	for _, language := range []string{"", "rust", "Go", "../go", "go/"} {
		if _, err := Load(t.Context(), AtCommit(o, head(t, o)), language, names); err == nil || !strings.Contains(err.Error(), "language") {
			t.Errorf("Load in %q: err = %v, want one about the language", language, err)
		}
	}
}

func TestRepoFileReplacesBuiltin(t *testing.T) {
	o := owner(t, map[string]string{
		".factory/reviewers/spec.md":     "Only check spelling.\n",
		".factory/reviewers/resource.md": "Check resource safety.\n",
	})
	got, err := Load(t.Context(), AtCommit(o, head(t, o)), config.Go, []string{"spec", "resource", "security"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Name != "spec" || got[0].Instructions != "Only check spelling.\n" {
		t.Errorf("spec = %+v, want the repo file", got[0])
	}
	if got[1].Name != "resource" || got[1].Instructions != "Check resource safety.\n" {
		t.Errorf("resource = %+v", got[1])
	}
	if got[2].Name != "security" || !strings.Contains(got[2].Instructions, "Secrets") {
		t.Errorf("security should stay built in, got %+v", got[2])
	}
}

func TestUnknownReviewerNamesFile(t *testing.T) {
	o := owner(t, nil)
	_, err := Load(t.Context(), AtCommit(o, head(t, o)), config.Go, []string{"spec", "x"})
	if err == nil || !strings.Contains(err.Error(), ".factory/reviewers/x.md") {
		t.Fatalf("err = %v, want one naming .factory/reviewers/x.md", err)
	}
}

func TestEmptyRepoFileIsAnError(t *testing.T) {
	o := owner(t, map[string]string{".factory/reviewers/spec.md": " \n\n"})
	_, err := Load(t.Context(), AtCommit(o, head(t, o)), config.Go, []string{"spec"})
	if err == nil || !strings.Contains(err.Error(), ".factory/reviewers/spec.md") {
		t.Fatalf("err = %v, want one naming the empty file", err)
	}
}

func TestShowErrorOtherThanNoFileIsReturned(t *testing.T) {
	o := owner(t, nil)
	// A commit that does not exist is not "no such file".
	_, err := Load(t.Context(), AtCommit(o, strings.Repeat("0", 40)), config.Go, []string{"spec"})
	if err == nil {
		t.Fatal("want an error for a commit that does not exist")
	}
	if errors.Is(err, gitx.ErrNoFile) {
		t.Fatalf("a missing commit was reported as a missing file: %v", err)
	}
	for _, name := range []string{"-bad", "main"} {
		if _, err := Load(t.Context(), AtCommit(o, name), config.Go, []string{"spec"}); err == nil {
			t.Fatalf("want an error for %q, which is not a hash", name)
		}
	}
}

func TestBadAndRepeatedNamesAreRefused(t *testing.T) {
	o := owner(t, nil)
	for _, names := range [][]string{{"../spec"}, {"Spec"}, {""}, {"spec", "spec"}, nil} {
		if _, err := Load(t.Context(), AtCommit(o, head(t, o)), config.Go, names); err == nil {
			t.Errorf("Load(%q) succeeded", names)
		}
	}
}

func TestLoadFromDir(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "spec.md"), "Only check spelling.\n")
	write(t, filepath.Join(dir, "resource.md"), "Check resource safety.\n")
	got, err := Load(t.Context(), InDir(dir), config.Go, []string{"spec", "resource", "security"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Instructions != "Only check spelling.\n" || got[1].Instructions != "Check resource safety.\n" {
		t.Errorf("got %+v, want the files", got)
	}
	if !strings.Contains(got[2].Instructions, "Secrets") {
		t.Errorf("security should stay built in, got %+v", got[2])
	}

	write(t, filepath.Join(dir, "spec.md"), " \n")
	if _, err := Load(t.Context(), InDir(dir), config.Go, []string{"spec"}); err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "spec.md")) {
		t.Errorf("err = %v, want one naming the empty file", err)
	}
	_, err = Load(t.Context(), InDir(dir), config.Go, []string{"x"})
	if err == nil || !strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), ".factory") {
		t.Errorf("err = %v, want one naming %s", err, dir)
	}

	for name, create := range map[string]func(path string) error{
		"directory": func(path string) error { return os.Mkdir(path, 0o700) },
		"link":      func(path string) error { return os.Symlink("nowhere", path) },
		"too large": func(path string) error { return os.WriteFile(path, make([]byte, 1<<20+1), 0o600) },
	} {
		path := filepath.Join(dir, "concurrency.md")
		os.RemoveAll(path)
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(t.Context(), InDir(dir), config.Go, []string{"concurrency"}); err == nil || errors.Is(err, gitx.ErrNoFile) {
			t.Errorf("%s: err = %v, want one that is not a missing file", name, err)
		}
	}
}

func TestParseVerdict(t *testing.T) {
	good := map[string]Verdict{
		"VERDICT: PASS":                      Pass,
		"VERDICT: PASS\n":                    Pass,
		"VERDICT: PASS  \r\nAll fine.":       Pass,
		"VERDICT: CHANGES\n- a.go:3 breaks":  Changes,
		"\n \n\t\nVERDICT: CHANGES\nbecause": Changes,
		"VERDICT: PASS\nVERDICT: CHANGES":    Pass,
	}
	for msg, want := range good {
		got, err := ParseVerdict(msg)
		if err != nil || got != want {
			t.Errorf("ParseVerdict(%q) = %q, %v; want %q", msg, got, err, want)
		}
	}
	bad := []string{
		"Looks good. VERDICT: PASS",
		"VERDICT: PASSED",
		"VERDICT: PASS.",
		"verdict: pass",
		"VERDICT:PASS",
		" VERDICT: PASS",
		"Thinking...\nVERDICT: PASS",
		"- VERDICT: PASS",
		"**VERDICT: PASS**",
		"",
		"  \n\n",
	}
	for _, msg := range bad {
		if got, err := ParseVerdict(msg); err == nil {
			t.Errorf("ParseVerdict(%q) = %q, want an error", msg, got)
		}
	}
}

func TestParseVerdictErrorQuotesLittle(t *testing.T) {
	long := strings.Repeat("é", 500)
	_, err := ParseVerdict(long)
	if err == nil {
		t.Fatal("want an error")
	}
	if n := strings.Count(err.Error(), "é"); n != 200 {
		t.Errorf("error quotes %d characters, want 200", n)
	}
	_, err = ParseVerdict("short answer")
	if err == nil || !strings.Contains(err.Error(), "short answer") {
		t.Errorf("err = %v, want it to quote the message", err)
	}
}

func TestFindingsInNameOrder(t *testing.T) {
	got := Findings(map[string]string{
		"security":    "VERDICT: CHANGES\nsecurity text\n",
		"concurrency": "VERDICT: CHANGES\nconcurrency text",
		"spec":        "VERDICT: PASS",
	})
	c, sec, s := strings.Index(got, "concurrency text"), strings.Index(got, "security text"), strings.Index(got, "VERDICT: PASS")
	if c < 0 || sec < 0 || s < 0 || c >= sec || sec >= s {
		t.Fatalf("findings out of order or incomplete:\n%s", got)
	}
	for _, name := range []string{"concurrency", "security", "spec"} {
		if !strings.Contains(got, "## "+name+"\n") {
			t.Errorf("no heading for %s in:\n%s", name, got)
		}
	}
	if Findings(nil) != "" {
		t.Errorf("Findings(nil) = %q, want empty", Findings(nil))
	}
}
