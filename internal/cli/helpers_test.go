package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

func TestMain(m *testing.M) { os.Exit(fakebin.Run(m)) }

const (
	testConfig = `language: go
base: main
checks: ["true"]
limits: { rounds: 1, step-timeout: 60s }
`
	testKey = "test-key-0123456789"
	// originURL is what the owner's checkout calls the origin.
	originURL = "https://git.example.com/team/repo.git"
	// work is what a builder does in its clone.
	work = "echo work >> work.txt && git add work.txt && git commit --quiet -m work"
	pass = "VERDICT: PASS\n\nNothing to change.\n"
)

// fixture is a bare origin, the owner's checkout of it, and where the factory
// keeps its jobs. The test runs in the checkout. The fakes of bob and gh
// refuse every call until the test scripts them.
type fixture struct {
	t                    *testing.T
	origin, owner, state string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Before hermetic, so that the Go build cache is where it always is.
	fakebin.Build(t)
	fakebin.Script(t, nil)
	fakebin.GHScript(t, nil)
	hermetic(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, origin: filepath.Join(root, "origin.git"), owner: filepath.Join(root, "owner"), state: filepath.Join(root, "state")}
	t.Setenv("XDG_STATE_HOME", f.state)
	git(t, root, "init", "--quiet", "--bare", f.origin)
	git(t, root, "clone", "--quiet", f.origin, f.owner)
	f.upstream(map[string]string{".factory.yml": testConfig, "Taskfile.yml": "version: '3'\ntasks: {}\n", "go.mod": "module example.com/repo\n\ngo 1.26\n"})
	git(t, f.owner, "config", "remote.origin.url", originURL)
	git(t, f.owner, "config", "url."+f.origin+".insteadOf", originURL)
	t.Chdir(f.owner)
	return f
}

// upstream commits files to the main branch, here and at the origin.
func (f *fixture) upstream(files map[string]string) {
	f.t.Helper()
	for name, content := range files {
		writeFile(f.t, filepath.Join(f.owner, name), content)
		git(f.t, f.owner, "add", "--", name)
	}
	git(f.t, f.owner, "commit", "--quiet", "-m", "change")
	git(f.t, f.owner, "push", "--quiet", "origin", "HEAD:main")
}

var gitExecPath = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	return strings.TrimSpace(string(out)), err
})

// hermetic keeps the developer's git configuration and key out of the test.
func hermetic(t *testing.T) {
	t.Helper()
	// The git on PATH may be a wrapper that takes long to start.
	execPath, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", execPath+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	global := filepath.Join(home, "global.gitconfig")
	system := filepath.Join(home, "system.gitconfig")
	writeFile(t, global, "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n\ttemplateDir =\n")
	writeFile(t, system, "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	for _, name := range []string{
		"BOB_API_KEY", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ASKPASS", "SSH_ASKPASS",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_DEFAULT_REF_FORMAT",
	} {
		t.Setenv(name, "") // restores the variable after the test
		_ = os.Unsetenv(name)
	}
}

// result is how a command ended.
type result struct {
	code           int
	stdout, stderr string
}

func (r result) String() string {
	return fmt.Sprintf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
}

// factory runs a command.
func (f *fixture) factory(args ...string) result {
	f.t.Helper()
	return runMain(f.t.Context(), args...)
}

func runMain(ctx context.Context, args ...string) result {
	var stdout, stderr bytes.Buffer
	code := Main(ctx, args, &stdout, &stderr)
	return result{code, stdout.String(), stderr.String()}
}

// want fails the test unless a command ends with this exit code.
func (f *fixture) want(code int, args ...string) result {
	f.t.Helper()
	r := f.factory(args...)
	if r.code != code {
		f.t.Fatalf("factory %q: want exit code %d, got %v", args, code, r)
	}
	return r
}

// oneLine fails the test unless the text is one line that has all of these.
func oneLineWith(t *testing.T, text string, want ...string) {
	t.Helper()
	if strings.Count(text, "\n") != 1 || !strings.HasSuffix(text, "\n") {
		t.Errorf("not one line: %q", text)
	}
	contains(t, text, want...)
}

func contains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in:\n%s", w, text)
		}
	}
}

func (f *fixture) store() *job.Store {
	f.t.Helper()
	id, err := gitx.Owner{Dir: f.owner}.RepoID(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	store, err := job.Open(filepath.Join(f.state, "factory"), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return store
}

// localDir is where the owner's own config for the repo is.
func (f *fixture) localDir() string {
	f.t.Helper()
	id, err := gitx.Owner{Dir: f.owner}.RepoID(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "factory", id)
}

func (f *fixture) job(id int) job.Job {
	f.t.Helper()
	j, err := f.store().Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

// path is a path in a job's directory.
func (f *fixture) path(id int, name string) string {
	f.t.Helper()
	return filepath.Join(f.store().Dir(id), name)
}

// add adds a job as it would be in a stage, with a spec that was approved.
func (f *fixture) add(feature string, stage job.Stage, edit ...func(*job.Job)) job.Job {
	f.t.Helper()
	store := f.store()
	j, err := store.Add(feature)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	h.Job.Stage = stage
	if stage != job.Queued {
		writeFile(f.t, f.path(j.ID, "spec.md"), specText(feature))
		h.Job.SpecHash = spec.Hash([]byte(specText(feature)))
	}
	for _, e := range edit {
		e(&h.Job)
	}
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
	return h.Job
}

// bobs makes the fake bob write specs, build and pass every review.
func (f *fixture) bobs(builder ...fakebin.Response) {
	f.t.Helper()
	if builder == nil {
		builder = []fakebin.Response{{Sh: work, Cost: 0.5}}
	}
	fakebin.Script(f.t, []fakebin.Rule{
		{Match: "ROLE: spec-writer", Responses: []fakebin.Response{{Final: specText("retry downloads"), Cost: 0.25}}},
		{Match: "ROLE: builder", Responses: builder},
		{Match: "ROLE: reviewer", Responses: []fakebin.Response{{Final: pass}}},
	})
}

func prURL(id int) string { return fmt.Sprintf("https://git.example.com/team/repo/pull/%d", 100+id) }

// forge makes the fake gh answer as GitHub does for the first three jobs, none
// of which has a PR yet. Their PRs are in this state afterwards.
func (f *fixture) forge(state string) {
	f.t.Helper()
	rules := []fakebin.GHRule{{Match: "auth status"}}
	for id := 1; id <= 3; id++ {
		branch := fmt.Sprintf("factory/%d-", id)
		rules = append(rules,
			fakebin.GHRule{Match: "pr list --head " + branch, Responses: []fakebin.GHResponse{{Stdout: "[]"}}},
			fakebin.GHRule{Match: "--head " + branch, Responses: []fakebin.GHResponse{{Stdout: prURL(id) + "\n"}}},
			fakebin.GHRule{Match: "pr view " + prURL(id) + " --json state", Responses: []fakebin.GHResponse{{Stdout: `{"state":"` + state + `"}`}}})
	}
	fakebin.GHScript(f.t, rules)
}

// created are the branches that PRs were opened for.
func created(t *testing.T) (branches []string) {
	t.Helper()
	for _, c := range fakebin.GHCalls(t) {
		if i := slices.Index(c.Args, "--head"); i >= 0 && slices.Contains(c.Args, "create") {
			branches = append(branches, c.Args[i+1])
		}
	}
	return branches
}

// pushed are the branches of jobs at the origin.
func (f *fixture) pushed() []string {
	f.t.Helper()
	return strings.Fields(git(f.t, f.origin, "for-each-ref", "--format=%(refname:short)", "refs/heads/factory/"))
}

// tool puts a script on PATH in front of everything else.
func (f *fixture) tool(name, script string) {
	f.t.Helper()
	dir := f.t.TempDir()
	writeFile(f.t, filepath.Join(dir, name), "#!/bin/sh\n"+script)
	if err := os.Chmod(filepath.Join(dir, name), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// waitFor returns the content of a file once it is a whole line.
func waitFor(t *testing.T, path string) string {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && bytes.HasSuffix(b, []byte("\n")) {
			return strings.TrimSpace(string(b))
		}
	}
	t.Fatalf("%s was never written", path)
	return ""
}

func specText(title string) string {
	return "# " + title + `

## Goal
Downloads are retried.

## Out of scope
- none

## Acceptance criteria
1. A failed download is retried.

## Proof
1. go test ./... -run TestRetry

## Unproven cloud behaviour
- none

## Protected paths
- none

## Open questions
- none
`
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
