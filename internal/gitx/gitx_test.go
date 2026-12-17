package gitx

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

const job = "factory/1-add-thing"

var gitExecPath = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	return strings.TrimSpace(string(out)), err
})

// hermetic keeps the developer's git configuration out of the test.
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
	for _, name := range append([]string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ASKPASS", "SSH_ASKPASS", "GIT_DEFAULT_REF_FORMAT"}, redirecting...) {
		t.Setenv(name, "") // restores the variable after the test
		os.Unsetenv(name)
	}
}

// fixture is a bare origin, an owner's checkout of it, and another
// developer's checkout to change the origin with.
type fixture struct {
	t                   *testing.T
	root, origin, other string
	owner               Owner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	hermetic(t)
	template.once.Do(func() {
		dir, err := os.MkdirTemp("", "gitx-test-")
		if err != nil {
			t.Fatal(err)
		}
		template.dir = dir
		f := fixtureAt(t, dir)
		git(t, dir, "init", "--quiet", "--bare", f.origin)
		git(t, dir, "clone", "--quiet", f.origin, f.other)
		commit(t, f.other, ".factory.yml", "base: main\n")
		f.upstream("Taskfile.yml", "version: 3\ntasks:\n  build:\n    cmds: [go build ./...]\n")
		git(t, dir, "clone", "--quiet", f.origin, f.owner.Dir)
	})
	f := fixtureAt(t, t.TempDir())
	if err := os.CopyFS(f.root, os.DirFS(template.dir)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{f.owner.Dir, f.other} {
		config := filepath.Join(dir, ".git", "config")
		writeFile(t, config, strings.ReplaceAll(readFile(t, config), template.dir, f.root))
	}
	return f
}

func fixtureAt(t *testing.T, root string) *fixture {
	return &fixture{
		t:      t,
		root:   root,
		origin: filepath.Join(root, "origin.git"),
		owner:  Owner{Dir: filepath.Join(root, "owner")},
		other:  filepath.Join(root, "other"),
	}
}

// template is a fixture to copy, since making one takes many git commands.
var template struct {
	once sync.Once
	dir  string
}

func TestMain(m *testing.M) {
	code := m.Run()
	if template.dir != "" {
		os.RemoveAll(template.dir)
	}
	os.Exit(code)
}

// upstream commits a file to the origin's main branch.
func (f *fixture) upstream(path, content string) {
	f.t.Helper()
	commit(f.t, f.other, path, content)
	git(f.t, f.other, "push", "--quiet", "origin", "HEAD:main")
}

func (f *fixture) clone() *Clone {
	f.t.Helper()
	c, err := f.owner.Clone(f.t.Context(), filepath.Join(f.root, "clone"), "main", job)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixture) fetch() {
	f.t.Helper()
	if err := f.owner.Fetch(f.t.Context(), "main"); err != nil {
		f.t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeScript(t *testing.T, path, content string) {
	t.Helper()
	writeFile(t, path, "#!/bin/sh\n"+content)
	if err := os.Chmod(path, 0o755); err != nil {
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

func commit(t *testing.T, dir, path, content string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, path), content)
	git(t, dir, "add", "--", path)
	git(t, dir, "commit", "--quiet", "-m", "change "+strconv.Quote(path))
}

// push pushes what the clone has.
func (f *fixture) push(c *Clone) error {
	f.t.Helper()
	return f.owner.Push(f.t.Context(), c.Dir, git(f.t, c.Dir, "rev-parse", "HEAD"), job, "")
}

func TestRepoIDAndOriginHost(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ url, hashed, name, host string }{
		{"https://git.example.com/org/thing.git", "git.example.com/org/thing", "thing", "git.example.com"},
		{"https://git.example.com/org/thing", "git.example.com/org/thing", "thing", "git.example.com"},
		{"https://git.example.com:8443/org/thing/", "git.example.com/org/thing", "thing", "git.example.com"},
		{"https://me:hunter2@git.example.com/org/thing.git", "git.example.com/org/thing", "thing", "git.example.com"},
		{"https://me:p@ss@git.example.com/org/thing.git", "git.example.com/org/thing", "thing", "git.example.com"},
		{"ssh://git@git.example.com:2222/org/thing.git", "git.example.com/org/thing", "thing", "git.example.com"},
		{"ssh://git@[2001:db8::1]:2222/org/thing.git", "2001:db8::1/org/thing", "thing", "2001:db8::1"},
		{"git@git.example.com:org/thing.git", "git.example.com/org/thing", "thing", "git.example.com"},
		{"git@git.example.com:thing.git", "git.example.com/thing", "thing", "git.example.com"},
		{"git@git.example.com:org/a thing:x.git", "git.example.com/org/a thing:x", "a-thing-x", "git.example.com"},
		{"https://git.example.com/org/..", "git.example.com/org/..", "..", "git.example.com"},
		{"https://git.example.com", "git.example.com", "git.example.com", "git.example.com"},
		{"https://git.example.com/org/thing.git?access_token=hunter2", "git.example.com/org/thing", "thing", "git.example.com"},
		{"/srv/git/thing.git", "/srv/git/thing", "thing", ""},
		{"file:///srv/git/thing.git", "/srv/git/thing", "thing", ""},
	} {
		git(t, f.owner.Dir, "config", "remote.origin.url", tc.url)
		id, err := f.owner.RepoID(t.Context())
		want := fmt.Sprintf("%s-%x", tc.name, sha256.Sum256([]byte(tc.hashed)))[:len(tc.name)+9]
		if err != nil || id != want {
			t.Errorf("%s: RepoID %q, %v; want %q", tc.url, id, err, want)
		}
		host, err := f.owner.OriginHost(t.Context())
		if host != tc.host || (err == nil) != (tc.host != "") {
			t.Errorf("%s: OriginHost %q, %v; want %q", tc.url, host, err, tc.host)
		}
	}

	// The host would be part of a password.
	for _, url := range []string{
		"https://me:hunt/er2@git.example.com/org/thing.git",
		"https://hunt/er2@git.example.com/org/thing.git",
		"ssh://me:hunt/er2@git.example.com/org/thing.git",
	} {
		git(t, f.owner.Dir, "config", "remote.origin.url", url)
		id, idErr := f.owner.RepoID(t.Context())
		host, hostErr := f.owner.OriginHost(t.Context())
		if idErr == nil || hostErr == nil || strings.Contains(fmt.Sprint(id, host, idErr, hostErr), "er2") {
			t.Errorf("%s: %q, %v; %q, %v", url, id, idErr, host, hostErr)
		}
	}

	git(t, f.owner.Dir, "remote", "remove", "origin")
	if id, err := f.owner.RepoID(t.Context()); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("no origin: %q, %v", id, err)
	}
}

func TestErrorsHideCredentials(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	t.Setenv("no_proxy", "*")
	ctx := t.Context()
	wantHidden := func(url string) {
		t.Helper()
		fetchErr := f.owner.Fetch(ctx, "main")
		pushErr := f.owner.Push(ctx, c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, "")
		_, hostErr := f.owner.OriginHost(ctx)
		_, idErr := f.owner.RepoID(ctx)
		all := fmt.Sprint(f.owner.Reachable(ctx), fetchErr, pushErr, hostErr, idErr)
		if fetchErr == nil || pushErr == nil || strings.Contains(all, "hunt") || strings.Contains(all, "er2") {
			t.Errorf("%s: %s", url, all)
		}
	}
	for _, url := range []string{
		"https://me:hunter2@127.0.0.1:1/org/thing.git",
		"https://hunter2@127.0.0.1:1/org/thing.git",
		"https://me:hunter2@[bad/org/thing.git",
		"https://me:hunt/er2@127.0.0.1:1/org/thing.git",
		"https://hunt/er2@127.0.0.1:1/org/thing.git",
		"https://me:hunt'er2@127.0.0.1:1/org/thing.git",
		"https://me:hunt er2@127.0.0.1:1/org/thing.git",
		"https://me:hunt%20er2@127.0.0.1:1/org/thing.git",
		"https://127.0.0.1:1/org/thing.git?access_token=hunter2",
		"https://127.0.0.1:1/org/thing.git?access_token=hunt'er2",
		"nosuch://me:hunter2@127.0.0.1/org/thing.git",
		"file://me:hunter2@host/no/such/thing.git",
	} {
		git(t, f.owner.Dir, "config", "remote.origin.url", url)
		wantHidden(url)
	}
	git(t, f.owner.Dir, "config", "remote.origin.url", "https://127.0.0.1:1/org/thing.git")
	git(t, f.owner.Dir, "config", "remote.origin.pushurl", "https://hunt/er2@127.0.0.1:1/org/thing.git")
	wantHidden("push URL")
	git(t, f.owner.Dir, "config", "--unset", "remote.origin.pushurl")
	git(t, f.owner.Dir, "config", "url.https://hunt/er2@127.0.0.1:1/.insteadOf", "https://127.0.0.1:1/")
	wantHidden("insteadOf")

	got := message(proc.Result{Stderr: "fatal: 'https://me:p@hunter2@h/x?token=hunter2': no\nssh://hunter2@h:1/y (git@h:z)\n"}, nil)
	if want := "fatal: 'https://h/x': no\nssh://h:1/y (git@h:z)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestReachable(t *testing.T) {
	f := newFixture(t)
	if err := f.owner.Reachable(t.Context()); err != nil {
		t.Error(err)
	}
	if err := os.Rename(f.origin, f.origin+".gone"); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Reachable(t.Context()); err == nil || !strings.Contains(err.Error(), "ls-remote") {
		t.Errorf("got %v", err)
	}
}

func TestRemoteHead(t *testing.T) {
	f := newFixture(t)
	head := func(branch string) string {
		t.Helper()
		got, err := f.owner.RemoteHead(t.Context(), branch)
		if err != nil {
			t.Error(err)
		}
		return got
	}
	main := git(t, f.other, "rev-parse", "HEAD")
	commit(t, f.other, "a.txt", "a\n")
	later := git(t, f.other, "rev-parse", "HEAD")
	// ls-remote takes a name for the end of one.
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/a/b", "HEAD:refs/heads/x/refs/heads/b", "HEAD:refs/tags/b")
	if got := head("b"); got != "" {
		t.Errorf("b is at %s, but there is none", got)
	}
	git(t, f.other, "push", "--quiet", "origin", "HEAD~1:refs/heads/b")
	for branch, want := range map[string]string{"b": main, "a/b": later, "main": main, "none": "", "refs/heads/b": ""} {
		if got := head(branch); got != want {
			t.Errorf("%s is at %q, want %q", branch, got, want)
		}
	}
	// It asks origin, not what was fetched.
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/b")
	if got := head("b"); got != later {
		t.Errorf("b is at %s", got)
	}
	if _, err := f.owner.RemoteHead(t.Context(), "--all"); err == nil {
		t.Error("that is not a branch")
	}
	if err := os.Rename(f.origin, f.origin+".gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.RemoteHead(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "ls-remote") {
		t.Errorf("got %v", err)
	}
}

func TestParseRemoteHead(t *testing.T) {
	hash := strings.Repeat("a", 40)
	for out, want := range map[string]string{
		"":                           "",
		hash + "\trefs/heads/b\n":    hash,
		hash + "\tx/refs/heads/b\n":  "",
		hash + "\trefs/heads/b/c\n":  "",
		hash + "\trefs/heads/b^{}\n": "",
		strings.Repeat("a", 64) + "\trefs/heads/b": strings.Repeat("a", 64),
	} {
		if got, err := parseRemoteHead(out, "b"); got != want || err != nil {
			t.Errorf("%q: %q, %v", out, got, err)
		}
	}
	for _, out := range []string{hash[:39] + "\trefs/heads/b\n", "HEAD\trefs/heads/b\n", hash + " refs/heads/b\n", "warning\n"} {
		if got, err := parseRemoteHead(out, "b"); err == nil {
			t.Errorf("%q: %q", out, got)
		}
	}
}

func TestPushLeavesAPIDFileOnlyWhileItRuns(t *testing.T) {
	f := newFixture(t)
	pidFile := filepath.Join(f.root, "push.pid")
	writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"), "cp '"+pidFile+"' '"+pidFile+".seen'\n")
	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	if err := f.owner.Push(t.Context(), c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, pidFile); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, pidFile+".seen"), "pgid") {
		t.Error("nothing is recorded")
	}
	if _, err := os.Lstat(pidFile); err == nil {
		t.Error("it is still there")
	}
}

func TestShowReadsOriginNotCheckout(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.owner.Dir, ".factory.yml"), "base: local edit\n")
	git(t, f.owner.Dir, "commit", "--quiet", "-am", "local commit")
	got, err := f.owner.Show(t.Context(), "main", ".factory.yml")
	if err != nil || string(got) != "base: main\n" {
		t.Fatalf("got %q, %v", got, err)
	}

	f.upstream(".factory.yml", "base: newer\n")
	f.fetch()
	got, err = f.owner.Show(t.Context(), "main", ".factory.yml")
	if err != nil || string(got) != "base: newer\n" {
		t.Fatalf("after Fetch: got %q, %v", got, err)
	}
}

func TestShow(t *testing.T) {
	f := newFixture(t)
	f.upstream("dir/a [1] *.md", "odd name\r\n\x00")
	f.upstream("dir/a 1 x.md", "wrong file\n")
	f.upstream("dir/\u00fc.md", "composed\n")
	if err := os.Symlink("Taskfile.yml", filepath.Join(f.other, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, f.other, "add", "link")
	git(t, f.other, "commit", "--quiet", "-m", "link")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:main")
	f.fetch()

	sub := filepath.Join(f.owner.Dir, "sub")
	writeFile(t, filepath.Join(sub, "x"), "")
	for _, o := range []Owner{f.owner, {Dir: sub}} {
		got, err := o.Show(t.Context(), "main", "dir/a [1] *.md")
		if err != nil || string(got) != "odd name\r\n\x00" {
			t.Errorf("%s: got %q, %v", o.Dir, got, err)
		}
		if _, err := o.Show(t.Context(), "main", "dir/missing.md"); !errors.Is(err, ErrNoFile) {
			t.Errorf("%s: missing file: %v", o.Dir, err)
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx        context.Context
		o          Owner
		base, path string
	}{
		"missing ref": {t.Context(), f.owner, "nosuch", ".factory.yml"},
		"no repo":     {t.Context(), Owner{Dir: f.root}, "main", ".factory.yml"},
		"cancelled":   {cancelled, f.owner, "main", "dir/missing.md"},
		"dot":         {t.Context(), f.owner, "main", "./.factory.yml"},
		"dot missing": {t.Context(), f.owner, "main", "./missing.md"},
		"two slashes": {t.Context(), f.owner, "main", "dir//a 1 x.md"},
		"dot dot":     {t.Context(), f.owner, "main", "dir/../.factory.yml"},
		"root":        {t.Context(), f.owner, "main", "."},
		"unnormal":    {t.Context(), f.owner, "main", "dir/u\u0308.md"},
		"directory":   {t.Context(), f.owner, "main", "dir"},
		"symlink":     {t.Context(), f.owner, "main", "link"},
	} {
		got, err := tc.o.Show(tc.ctx, tc.base, tc.path)
		if name == "unnormal" && errors.Is(err, ErrNoFile) && runtime.GOOS != "darwin" {
			continue // only macOS treats the two spellings as one name
		}
		if err == nil || errors.Is(err, ErrNoFile) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

// Stale locks are removed as if nothing ran in the clone.
func TestCloneStartsNoMaintenance(t *testing.T) {
	f := newFixture(t)
	git(t, f.root, "config", "--global", "maintenance.auto", "true")
	git(t, f.root, "config", "--global", "gc.auto", "1")
	// In the background it would go on after the test.
	git(t, f.root, "config", "--global", "maintenance.autoDetach", "false")
	commitTraced := func(dir string) string {
		return git(t, dir, "-c", "alias.traced=!GIT_TRACE=1 git commit --quiet --allow-empty -m x", "traced")
	}
	const started = "git maintenance run"
	if trace := commitTraced(f.other); !strings.Contains(trace, started) {
		t.Errorf("no maintenance elsewhere either, so this test proves nothing:\n%s", trace)
	}
	c := f.clone()
	if trace := commitTraced(c.Dir); strings.Contains(trace, started) {
		t.Errorf("a commit starts maintenance:\n%s", trace)
	}
	for key, want := range map[string]string{"gc.auto": "0", "maintenance.auto": "false"} {
		if got := git(t, c.Dir, "config", key); got != want {
			t.Errorf("%s is %s", key, got)
		}
	}
}

// With the owner's setting, the builder's git would start a daemon that runs
// on after the builder.
func TestCloneStartsNoFileSystemMonitor(t *testing.T) {
	f := newFixture(t)
	git(t, f.root, "config", "--global", "core.fsmonitor", "true")
	t.Cleanup(func() {
		for _, dir := range []string{"clone", "owner"} {
			cmd := exec.Command("git", "fsmonitor--daemon", "stop")
			cmd.Dir = filepath.Join(f.root, dir)
			cmd.Run()
		}
	})
	c := f.clone()
	git(t, c.Dir, "status")
	if got := git(t, c.Dir, "config", "core.fsmonitor"); got != "false" {
		t.Errorf("core.fsmonitor is %s", got)
	}
	if _, err := os.Lstat(filepath.Join(c.Dir, ".git", "fsmonitor--daemon.ipc")); err == nil {
		t.Error("git has started its daemon")
	}
}

// Links in the owner's template, as a dotfile manager makes them, would lead
// the builder to the owner's files.
func TestCloneWithoutOwnersTemplate(t *testing.T) {
	f := newFixture(t)
	dotfiles, template := filepath.Join(f.root, "dotfiles"), filepath.Join(f.root, "owners-template")
	writeScript(t, filepath.Join(dotfiles, "hooks", "post-checkout"), "touch hook-ran\n")
	writeFile(t, filepath.Join(dotfiles, "exclude"), "*.log\n")
	err := errors.Join(os.MkdirAll(filepath.Join(template, "info"), 0o700),
		os.Symlink(filepath.Join(dotfiles, "hooks"), filepath.Join(template, "hooks")),
		os.Symlink(filepath.Join(dotfiles, "exclude"), filepath.Join(template, "info", "exclude")))
	if err != nil {
		t.Fatal(err)
	}
	git(t, f.root, "config", "--global", "init.templateDir", template)
	c := f.clone()
	for _, name := range []string{"hooks", "info/exclude"} {
		if _, err := os.Lstat(filepath.Join(c.Dir, ".git", name)); err == nil {
			t.Errorf("the clone has the template's %s", name)
		}
	}
}

// The program reads HEAD, which says nothing if the refs are in tables.
func TestCloneKeepsRefsInFiles(t *testing.T) {
	f := newFixture(t)
	git(t, f.root, "config", "--global", "init.defaultRefFormat", "reftable")
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "reftable")
	if got := git(t, f.checkout().Dir, "rev-parse", "--show-ref-format"); got != "reftable" {
		t.Skipf("this git keeps refs in %s", got)
	}
	c := f.clone()
	if branch, err := c.Branch(); branch != job || err != nil {
		t.Errorf("branch %q, %v", branch, err)
	}
	// The checkout's refs may be anywhere.
	commit(t, c.Dir, "a.txt", "a\n")
	v, base := f.merged(c)
	if paths, err := v.ChangedPaths(t.Context(), base); err != nil || !slices.Equal(paths, []string{"a.txt"}) {
		t.Errorf("%q, %v", paths, err)
	}
	// A builder may move them.
	git(t, c.Dir, "refs", "migrate", "--ref-format=reftable")
	if branch, err := c.Branch(); !errors.Is(err, ErrClone) {
		t.Errorf("branch %q, %v", branch, err)
	}
}

// Git may still be packing refs in the background, and removes files and
// directories as it does.
func TestNamesThatVanish(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	heads := filepath.Join(c.Dir, ".git", "refs", "heads")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			dir := filepath.Join(heads, "y"+strconv.Itoa(i%5))
			os.MkdirAll(dir, 0o700)
			os.WriteFile(filepath.Join(dir, "x.lock"), nil, 0o600)
			os.RemoveAll(dir)
		}
	}()
	for range 500 {
		if err := c.RemoveStaleLocks(); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	<-done
}

func TestCloneHasNoRemote(t *testing.T) {
	f := newFixture(t)
	f.upstream("new.txt", "new\n")
	f.fetch()
	c := f.clone()
	if remotes := git(t, c.Dir, "remote"); remotes != "" {
		t.Errorf("remotes: %q", remotes)
	}
	branch, err := c.Branch()
	if err != nil || branch != job {
		t.Errorf("branch %q, %v", branch, err)
	}
	head, want := git(t, c.Dir, "rev-parse", "HEAD"), git(t, f.origin, "rev-parse", "main")
	if head != want || git(t, c.Dir, "rev-parse", "refs/factory/base") != want {
		t.Errorf("HEAD %q; want %q", head, want)
	}
	if got := readFile(t, filepath.Join(c.Dir, "new.txt")); got != "new\n" {
		t.Errorf("new.txt: %q", got)
	}
	if got := git(t, c.Dir, "status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
	entries, err := os.ReadDir(f.root)
	if err != nil || len(entries) != 4 {
		t.Errorf("left behind: %v, %v", entries, err)
	}
}

func TestCloneFromLinkedWorktree(t *testing.T) {
	f := newFixture(t)
	linked := filepath.Join(f.root, "linked")
	git(t, f.owner.Dir, "worktree", "add", "--quiet", "-b", "side", linked)
	c, err := Owner{Dir: linked}.Clone(t.Context(), filepath.Join(f.root, "clone"), "main", job)
	if err != nil {
		t.Fatal(err)
	}
	commit(t, c.Dir, "a.txt", "a\n")
	if err := (Owner{Dir: linked}).Push(t.Context(), c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, ""); err != nil {
		t.Fatal(err)
	}
}

func TestCloneRelativeOwner(t *testing.T) {
	f := newFixture(t)
	t.Chdir(f.root)
	c, err := Owner{Dir: "owner"}.Clone(t.Context(), "clone", "main", job)
	if err != nil {
		t.Fatal(err)
	}
	commit(t, c.Dir, "a.txt", "a\n")
	if err := (Owner{Dir: "owner"}).Push(t.Context(), c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, ""); err != nil {
		t.Fatal(err)
	}
}

func TestCloneFailure(t *testing.T) {
	f := newFixture(t)
	dst := filepath.Join(f.root, "clone")
	if _, err := f.owner.Clone(t.Context(), dst, "nosuch", job); err == nil {
		t.Error("missing base: no error")
	}
	if entries, err := os.ReadDir(f.root); err != nil || len(entries) != 3 {
		t.Errorf("left behind: %v, %v", entries, err)
	}

	writeFile(t, filepath.Join(dst, "precious"), "x")
	if _, err := f.owner.Clone(t.Context(), dst, "main", job); err == nil {
		t.Error("existing destination: no error")
	}
	if got := readFile(t, filepath.Join(dst, "precious")); got != "x" {
		t.Errorf("existing destination changed: %q", got)
	}
}

func TestCloneReplacesPartialClone(t *testing.T) {
	f := newFixture(t)
	partial := filepath.Join(f.root, "clone") + partialSuffix
	git(t, f.root, "init", "--quiet", partial)
	writeFile(t, filepath.Join(partial, "leftover"), "x")
	c := f.clone()
	if _, err := os.Stat(filepath.Join(c.Dir, "leftover")); err == nil {
		t.Error("the clone contains files from an earlier attempt")
	}
	if _, err := os.Stat(partial); err == nil {
		t.Error("the partial clone is still there")
	}
}

func TestBadNamesAreRefused(t *testing.T) {
	f := newFixture(t)
	c, v := f.clone(), f.checkout()
	head := git(t, c.Dir, "rev-parse", "HEAD")
	ctx := t.Context()
	for _, name := range []string{"", "-f", "--upload-pack=touch x", "a:refs/heads/main", "a b", "a..b", "a@{1}", "+a*"} {
		_, showErr := f.owner.Show(ctx, name, ".factory.yml")
		_, baseErr := f.owner.Clone(ctx, filepath.Join(f.root, "x"), name, job)
		_, branchErr := f.owner.Clone(ctx, filepath.Join(f.root, "x"), "main", name)
		_, fetchErr := v.FetchBase(ctx, f.owner, name)
		_, jobErr := v.FetchJob(ctx, c, name)
		for i, err := range []error{f.owner.Fetch(ctx, name), showErr, baseErr, branchErr, fetchErr, jobErr,
			v.Start(ctx, name, head), f.owner.Push(ctx, c.Dir, head, name, "")} {
			if err == nil || !strings.Contains(err.Error(), "invalid branch name") {
				t.Errorf("%q: call %d: %v", name, i, err)
			}
		}
	}
	if refs := git(t, f.origin, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Errorf("origin refs: %s", refs)
	}
}

func TestOwnerCheckoutUntouched(t *testing.T) {
	f := newFixture(t)
	git(t, f.owner.Dir, "switch", "--quiet", "-c", "wip")
	writeFile(t, filepath.Join(f.owner.Dir, "Taskfile.yml"), "local edit\n")
	writeFile(t, filepath.Join(f.owner.Dir, "staged.txt"), "staged\n")
	git(t, f.owner.Dir, "add", "staged.txt")
	git(t, f.owner.Dir, "tag", "-a", "-m", "not for others", "private", "origin/main")
	git(t, f.owner.Dir, "config", "push.followTags", "true")
	writeFile(t, filepath.Join(f.owner.Dir, "untracked.txt"), "untracked\n")
	state := func() string {
		return strings.Join([]string{
			git(t, f.owner.Dir, "status", "--porcelain"),
			git(t, f.owner.Dir, "symbolic-ref", "HEAD"),
			git(t, f.owner.Dir, "for-each-ref", "refs/heads", "refs/tags", "refs/stash"),
			git(t, f.owner.Dir, "config", "--local", "--list"),
			readFile(t, filepath.Join(f.owner.Dir, "Taskfile.yml")),
		}, "\n")
	}
	before := state()

	git(t, f.other, "tag", "v1")
	git(t, f.other, "push", "--quiet", "origin", "v1")
	f.upstream("a.txt", "a\n")
	f.fetch()
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	git(t, c.Dir, "tag", "job-tag")
	f.upstream("c.txt", "c\n")
	f.fetch()
	v, _ := f.merged(c)
	head, err := v.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Push(t.Context(), v.Dir, head, job, ""); err != nil {
		t.Fatal(err)
	}
	if after := state(); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
	if got := git(t, f.origin, "rev-parse", "refs/heads/"+job); got != head {
		t.Errorf("pushed %s, want %s", got, head)
	}
	if tags := git(t, f.origin, "tag"); tags != "v1" {
		t.Errorf("origin tags: %q", tags)
	}
}

func TestCloneNeverUsesEnclosingRepo(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.owner.Dir, "jobs", "1")
	writeFile(t, filepath.Join(dir, "keep"), "x")
	c := &Clone{Dir: dir}
	if branch, err := c.Branch(); !errors.Is(err, ErrClone) {
		t.Errorf("clone: %q, %v", branch, err)
	}
	v := f.checkout()
	if head, err := v.FetchJob(t.Context(), c, "main"); !errors.Is(err, ErrClone) {
		t.Errorf("clone: %q, %v", head, err)
	}
	if head, err := (&Checkout{Dir: dir}).Head(t.Context()); err == nil || errors.Is(err, ErrClone) {
		t.Errorf("checkout: %q, %v", head, err)
	}
}

func TestTipOfClone(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	tip := func(branch string) string {
		t.Helper()
		got, err := c.Tip(t.Context(), branch)
		if err != nil {
			t.Error(err)
		}
		return got
	}
	first := git(t, c.Dir, "rev-parse", "HEAD")
	if got := tip(job); got != first {
		t.Errorf("got %q, want %s", got, first)
	}
	// What else the clone has checked out does not count.
	git(t, c.Dir, "checkout", "--quiet", "-b", "other")
	commit(t, c.Dir, "a.txt", "a\n")
	git(t, c.Dir, "update-ref", "refs/heads/x/refs/heads/"+job, "HEAD")
	if got := tip(job); got != first {
		t.Errorf("got %q, want %s", got, first)
	}
	if got, want := tip("other"), git(t, c.Dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("got %q, want %s", got, want)
	}
	git(t, c.Dir, "branch", "--quiet", "-D", job)
	if got := tip(job); got != "" {
		t.Errorf("got %q", got)
	}
	if got, err := c.Tip(t.Context(), "--all"); err == nil || !strings.Contains(err.Error(), "invalid branch name") {
		t.Errorf("%q, %v", got, err)
	}
	// Wherever it is run, it asks no other repository.
	inside := &Clone{Dir: filepath.Join(f.owner.Dir, "jobs", "1", "clone")}
	writeFile(t, filepath.Join(inside.Dir, "keep"), "x")
	git(t, f.owner.Dir, "branch", "--quiet", job)
	for _, broken := range []*Clone{inside, {Dir: filepath.Join(f.root, "none")}, {Dir: filepath.Join(f.root, "none", "none")}} {
		if got, err := broken.Tip(t.Context(), job); !errors.Is(err, ErrClone) {
			t.Errorf("%s: %q, %v", broken.Dir, got, err)
		}
	}
	git(t, c.Dir, "config", "core.repositoryFormatVersion", "9")
	if got, err := c.Tip(t.Context(), job); !errors.Is(err, ErrClone) {
		t.Errorf("%q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Tip(ctx, job); !errors.Is(err, context.Canceled) || errors.Is(err, ErrClone) {
		t.Errorf("cancelled: %v", err)
	}
}

// A clone can make git wait, as FetchJob's.
func TestTipOfCloneThatHangs(t *testing.T) {
	old := gitTimeout
	t.Cleanup(func() { gitTimeout = old })
	gitTimeout = 2 * time.Second
	f := newFixture(t)
	c := f.clone()
	config := filepath.Join(c.Dir, ".git", "config")
	if err := errors.Join(os.Remove(config), syscall.Mkfifo(config, 0o600)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Tip(t.Context(), job); !errors.Is(err, ErrClone) || !errors.Is(err, proc.ErrTimeout) {
		t.Errorf("err = %v", err)
	}
}

func TestBranchOfClone(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, c.Dir, "tag", job) // makes the short branch name ambiguous
	if branch, err := c.Branch(); err != nil || branch != job {
		t.Errorf("got %q, %v", branch, err)
	}
	git(t, c.Dir, "checkout", "--quiet", "--detach")
	if branch, err := c.Branch(); err != nil || branch != "" {
		t.Errorf("detached: %q, %v", branch, err)
	}
	head := filepath.Join(c.Dir, ".git", "HEAD")
	for text, want := range map[string]string{
		"ref:refs/heads/a/b":                     "a/b",
		"ref: \trefs/heads/x \n\n":               "x",
		"ref: refs/tags/x\n":                     "refs/tags/x",
		strings.Repeat("0", 40) + "\n":           "",
		strings.Repeat("x", maxHead):             "",
		"ref: refs/heads/.invalid\n":             "error",
		strings.Repeat("x", maxHead+1):           "error",
		"ref: a" + strings.Repeat("\n", maxHead): "error",
	} {
		writeFile(t, head, text)
		branch, err := c.Branch()
		if want == "error" && !errors.Is(err, ErrClone) || want != "error" && (branch != want || err != nil) {
			t.Errorf("%.40q: %q, %v", text, branch, err)
		}
	}
	// None of these is opened, which might take forever.
	outside := filepath.Join(f.root, "outside")
	writeFile(t, filepath.Join(outside, "HEAD"), "ref: refs/heads/"+job+"\n")
	for name, put := range map[string]func(path string) error{
		"pipe":         func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"link":         func(path string) error { return os.Symlink("config", path) },
		"link outside": func(path string) error { return os.Symlink(filepath.Join(outside, "HEAD"), path) },
		"directory":    func(path string) error { return os.Mkdir(path, 0o700) },
		"nothing":      func(string) error { return nil },
	} {
		if err := errors.Join(os.RemoveAll(head), put(head)); err != nil {
			t.Fatal(err)
		}
		if branch, err := c.Branch(); !errors.Is(err, ErrClone) {
			t.Errorf("%s: %q, %v", name, branch, err)
		}
	}
	for name, put := range map[string]func(path string) error{
		"pipe": func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"link": func(path string) error { return os.Symlink(outside, path) },
		"file": func(path string) error { return os.WriteFile(path, []byte("gitdir: "+outside), 0o600) },
	} {
		for _, path := range []string{filepath.Join(c.Dir, ".git"), c.Dir} {
			if path == c.Dir && name == "link" {
				continue // the caller has looked
			}
			if err := errors.Join(os.RemoveAll(path), put(path)); err != nil {
				t.Fatal(err)
			}
			if branch, err := c.Branch(); !errors.Is(err, ErrClone) {
				t.Errorf("%s at %s: %q, %v", name, path, branch, err)
			}
			if err := c.RemoveStaleLocks(); !errors.Is(err, ErrClone) {
				t.Errorf("%s at %s: %v", name, path, err)
			}
			if path == c.Dir {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				f.clone()
			}
		}
	}
}

func TestPushNeverForces(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	// Configuration that forces a push must not matter.
	git(t, f.owner.Dir, "config", "remote.origin.push", "+refs/factory/jobs/*:refs/heads/*")
	commit(t, c.Dir, "a.txt", "a\n")
	if err := f.push(c); err != nil {
		t.Fatal(err)
	}
	commit(t, c.Dir, "a.txt", "more\n")
	if err := f.push(c); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}

	git(t, f.other, "fetch", "--quiet", "origin", job)
	git(t, f.other, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	commit(t, f.other, "a.txt", "someone else\n")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/"+job)
	remote := git(t, f.origin, "rev-parse", job)
	wantRefused := func(what string) {
		t.Helper()
		if err := f.push(c); err == nil || !strings.Contains(err.Error(), "git push") || errors.Is(err, ErrLocal) {
			t.Errorf("%s: %v", what, err)
		}
		if got := git(t, f.origin, "rev-parse", job); got != remote {
			t.Errorf("%s: remote moved from %s to %s", what, remote, got)
		}
	}
	commit(t, c.Dir, "b.txt", "b\n")
	wantRefused("diverged remote")
	git(t, c.Dir, "commit", "--quiet", "--amend", "-m", "rewritten")
	wantRefused("rewritten branch")
	git(t, f.owner.Dir, "config", "remote.origin.mirror", "true")
	wantRefused("mirror remote")
}

// snapshot is every file below dir, also of a repository, with its mode and
// content.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[path] = info.Mode().String()
		if info.Mode().IsRegular() {
			files[path] += " " + readFile(t, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// workingTree is snapshot without the repository itself.
func workingTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := snapshot(t, dir)
	maps.DeleteFunc(files, func(path, _ string) bool {
		rel, err := filepath.Rel(filepath.Join(dir, ".git"), path)
		return err != nil || filepath.IsLocal(rel)
	})
	if len(files) < 2 {
		t.Fatalf("only %v", files)
	}
	return files
}

func TestPushHooksSeeTheJob(t *testing.T) {
	for name, hooks := range map[string]string{"default": ".git/hooks", "relative hooksPath": "tools/hooks"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if name != "default" {
				git(t, f.owner.Dir, "config", "core.hooksPath", hooks)
			}
			ran := filepath.Join(f.root, "ran")
			writeScript(t, filepath.Join(f.owner.Dir, hooks, "pre-push"),
				"echo edited by hook >>Taskfile.yml\n"+
					"git ls-files '*.txt' >'"+ran+"'\n"+
					"if grep -q WIP Taskfile.yml; then echo found WIP >&2; exit 1; fi\n")
			writeFile(t, filepath.Join(f.owner.Dir, "Taskfile.yml"), "WIP\n")
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			// The job must not be able to replace the owner's hook.
			commit(t, c.Dir, "tools/hooks/pre-push", "#!/bin/sh\necho job hook >'"+ran+"'\n")
			git(t, c.Dir, "update-index", "--chmod=+x", "tools/hooks/pre-push")
			git(t, c.Dir, "commit", "--quiet", "-m", "executable")
			files, trees := workingTree(t, f.owner.Dir), git(t, f.owner.Dir, "worktree", "list")
			if err := f.push(c); err != nil {
				t.Fatal(err)
			}
			if after := workingTree(t, f.owner.Dir); !maps.Equal(files, after) {
				t.Errorf("before:\n%q\nafter:\n%q", files, after)
			}
			if after := git(t, f.owner.Dir, "worktree", "list"); after != trees {
				t.Errorf("worktrees before:\n%s\nafter:\n%s", trees, after)
			}
			if got := readFile(t, ran); got != "a.txt\n" {
				t.Errorf("the hook saw %q", got)
			}
			if got, want := git(t, f.origin, "rev-parse", job), git(t, c.Dir, "rev-parse", "HEAD"); got != want {
				t.Errorf("pushed %s, want %s", got, want)
			}
		})
	}
}

func TestFailedPushLeavesNothing(t *testing.T) {
	setup := func(t *testing.T, hook string) (f *fixture, c *Clone, wantUnchanged func()) {
		f = newFixture(t)
		// The owner's own worktree, whose directory is away, must survive.
		away := filepath.Join(f.root, "away")
		git(t, f.owner.Dir, "worktree", "add", "--quiet", "--detach", away)
		if err := os.Rename(away, away+"-for-now"); err != nil {
			t.Fatal(err)
		}
		writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"), hook)
		c = f.clone()
		commit(t, c.Dir, "a.txt", "a\n")
		state := func() string {
			entries, err := os.ReadDir(f.root)
			return fmt.Sprint(entries, err, git(t, f.owner.Dir, "worktree", "list", "--porcelain"), git(t, f.origin, "for-each-ref"))
		}
		before := state()
		return f, c, func() {
			t.Helper()
			if after := state(); after != before {
				t.Errorf("before:\n%s\nafter:\n%s", before, after)
			}
		}
	}
	t.Run("rejected", func(t *testing.T) {
		f, c, wantUnchanged := setup(t, "echo not today >&2; exit 1\n")
		if err := f.push(c); err == nil || !strings.Contains(err.Error(), "not today") || errors.Is(err, ErrLocal) {
			t.Errorf("got %v", err)
		}
		wantUnchanged()
	})
	const hang = "echo $$ >\"$(git rev-parse --git-common-dir)/started\"; exec sleep 60\n"
	t.Run("cancelled", func(t *testing.T) {
		f, c, wantUnchanged := setup(t, hang)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(f.owner.Dir, ".git", "started")); err == nil {
					cancel()
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		if err := f.owner.Push(ctx, c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, ""); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v", err)
		}
		wantUnchanged()
	})
	t.Run("timed out", func(t *testing.T) {
		f, c, wantUnchanged := setup(t, hang)
		old := pushTimeout
		pushTimeout = time.Second
		t.Cleanup(func() { pushTimeout = old })
		if err := f.push(c); !errors.Is(err, proc.ErrTimeout) || !strings.Contains(err.Error(), "git push") {
			t.Errorf("got %v", err)
		}
		wantUnchanged()
	})
}

// What fails before origin is asked is not the job's doing.
func TestPushFailsLocally(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, f *fixture, c *Clone){
		"worktree": func(t *testing.T, f *fixture, c *Clone) {
			// Git keeps the push worktree's administrative entry under the
			// owner's .git/worktrees. A regular file there makes git worktree
			// add fail for root and anyone else, where a read-only parent
			// would stop only the latter.
			trees := filepath.Join(f.owner.Dir, ".git", "worktrees")
			if err := os.RemoveAll(trees); err != nil {
				t.Fatal(err)
			}
			writeFile(t, trees, "")
			t.Cleanup(func() { os.RemoveAll(trees) })
		},
		"fetch": func(t *testing.T, f *fixture, c *Clone) {
			// As a git that was killed leaves it.
			writeFile(t, filepath.Join(f.owner.Dir, ".git", "refs", "factory", "jobs", job+".lock"), "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c, err := f.owner.Clone(t.Context(), filepath.Join(f.root, "job", "clone"), "main", job)
			if err != nil {
				t.Fatal(err)
			}
			commit(t, c.Dir, "a.txt", "a\n")
			damage(t, f, c)
			if err := f.push(c); !errors.Is(err, ErrLocal) {
				t.Errorf("got %v", err)
			}
			if refs := git(t, f.origin, "for-each-ref", "refs/heads/factory"); refs != "" {
				t.Errorf("origin has %s", refs)
			}
		})
	}
}

// A push that is cancelled in its set-up has not failed on this machine: it
// was only stopped. Its set-up starts by waiting for the owner's lock.
func TestPushCancelledInItsSetUp(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	started := filepath.Join(f.root, "started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.owner.Lock = func(ctx context.Context) (func(), error) {
		writeFile(t, started, "")
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	err := f.owner.Push(ctx, c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), job, "")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrLocal) {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(started); err != nil {
		t.Errorf("the push was not stopped in its set-up: %v", err)
	}
}

func TestPushUsesItsOwnTimeout(t *testing.T) {
	f := newFixture(t)
	writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"), "sleep 3\n")
	c := f.clone()
	old := gitTimeout
	gitTimeout = 2 * time.Second
	t.Cleanup(func() { gitTimeout = old })
	if err := f.push(c); err != nil {
		t.Error(err)
	}
}

func TestPushAfterKilledPush(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, f *fixture, tree string){
		"complete": func(*testing.T, *fixture, string) {},
		"locked": func(t *testing.T, f *fixture, tree string) {
			git(t, f.owner.Dir, "worktree", "lock", tree)
		},
		"directory gone": func(t *testing.T, f *fixture, tree string) {
			if err := os.RemoveAll(tree); err != nil {
				t.Fatal(err)
			}
		},
		"not linked yet": func(t *testing.T, f *fixture, tree string) {
			if err := os.Remove(filepath.Join(tree, ".git")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clone()
			trees := git(t, f.owner.Dir, "worktree", "list")
			tree := c.Dir + pushSuffix
			git(t, f.owner.Dir, "worktree", "add", "--quiet", "--detach", tree)
			damage(t, f, tree)
			if err := f.push(c); err != nil {
				t.Fatal(err)
			}
			if after := git(t, f.owner.Dir, "worktree", "list"); after != trees {
				t.Errorf("worktrees before:\n%s\nafter:\n%s", trees, after)
			}
			if _, err := os.Stat(tree); err == nil {
				t.Error("the worktree is still there")
			}
		})
	}
}

func TestPushAfterHookThatLeavesReadOnlyDirectories(t *testing.T) {
	f := newFixture(t)
	writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"), "mkdir -p cache/x && touch cache/x/y && chmod 500 cache/x cache\n")
	c := f.clone()
	trees := git(t, f.owner.Dir, "worktree", "list")
	for range 2 {
		commit(t, c.Dir, "a.txt", "a\n"+git(t, c.Dir, "rev-parse", "HEAD"))
		if err := f.push(c); err != nil {
			t.Fatal(err)
		}
		if after := git(t, f.owner.Dir, "worktree", "list"); after != trees {
			t.Errorf("worktrees before:\n%s\nafter:\n%s", trees, after)
		}
		if left, _ := filepath.Glob(c.Dir + pushSuffix + "*"); len(left) != 0 {
			t.Errorf("left behind: %v", left)
		}
	}
}

// Files that nobody can remove are out of the way of later pushes.
func TestPushAfterHookThatLeavesUnremovableFiles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs chflags")
	}
	f := newFixture(t)
	t.Cleanup(func() { exec.Command("chflags", "-R", "nouchg", f.root).Run() })
	writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"), "mkdir cache && touch cache/y && chflags uchg cache/y\n")
	c := f.clone()
	trees := git(t, f.owner.Dir, "worktree", "list")
	for range 2 {
		commit(t, c.Dir, "a.txt", "a\n"+git(t, c.Dir, "rev-parse", "HEAD"))
		if err := f.push(c); err != nil {
			t.Fatal(err)
		}
		if after := git(t, f.owner.Dir, "worktree", "list"); after != trees {
			t.Errorf("worktrees before:\n%s\nafter:\n%s", trees, after)
		}
	}
}

// A hook for checkouts may take long, as when it installs dependencies.
func TestPushRunsNoCheckoutHook(t *testing.T) {
	for name, hooks := range map[string]string{"default": ".git/hooks", "relative hooksPath": "tools/hooks"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if name != "default" {
				git(t, f.owner.Dir, "config", "core.hooksPath", hooks)
			}
			ran := filepath.Join(f.root, "ran")
			writeScript(t, filepath.Join(f.owner.Dir, hooks, "post-checkout"), "echo checkout >>'"+ran+"'\n")
			writeScript(t, filepath.Join(f.owner.Dir, hooks, "pre-push"), "echo push >>'"+ran+"'\n")
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			if err := f.push(c); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, ran); got != "push\n" {
				t.Errorf("ran %q", got)
			}
		})
	}
}

// The owner's hooks run for a push only. Fetching, forgetting and fetching
// the base into a checkout run none in the owner's repository.
func TestOwnerHooksRunOnlyForAPush(t *testing.T) {
	f := newFixture(t)
	ran, pushed := filepath.Join(f.root, "ran"), filepath.Join(f.root, "pushed")
	hooks := filepath.Join(f.owner.Dir, ".git", "hooks")
	writeScript(t, filepath.Join(hooks, "reference-transaction"), "cat >>'"+ran+"'\n")
	writeScript(t, filepath.Join(hooks, "pre-push"), "echo push >>'"+pushed+"'\n")
	noHook := func(what string) {
		t.Helper()
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("%s ran the hook:\n%s", what, readFile(t, ran))
		}
	}

	f.upstream("new.txt", "new\n")
	f.fetch()
	noHook("Fetch")
	git(t, f.other, "commit", "--quiet", "--allow-empty", "-m", "theirs")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/factory/2-theirs")
	if _, err := f.owner.FetchBranch(t.Context(), "factory/2-theirs"); err != nil {
		t.Fatal(err)
	}
	noHook("FetchBranch")
	if _, err := f.checkout().FetchBase(t.Context(), f.owner, "main"); err != nil {
		t.Fatal(err)
	}
	noHook("FetchBase")

	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	if err := f.push(c); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, pushed); got != "push\n" {
		t.Errorf("the push hook ran %q", got)
	}
	// The fetch before the push is not the push.
	if _, err := os.Stat(ran); err == nil && strings.Contains(readFile(t, ran), "refs/factory/") {
		t.Errorf("the hook saw the owner's refs:\n%s", readFile(t, ran))
	}
	if err := os.RemoveAll(ran); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Forget(t.Context(), job, c.Dir); err != nil {
		t.Fatal(err)
	}
	noHook("Forget")
}

func TestHas(t *testing.T) {
	f := newFixture(t)
	head := git(t, f.owner.Dir, "rev-parse", "HEAD")
	for commit, want := range map[string]bool{head: true, strings.Repeat("0", len(head)-1) + "1": false} {
		if got, err := f.owner.Has(t.Context(), commit); got != want || err != nil {
			t.Errorf("%s: %v, %v", commit, got, err)
		}
	}
	if _, err := f.owner.Has(t.Context(), "HEAD"); err == nil {
		t.Error("HEAD is not a hash")
	}
	if _, err := (Owner{Dir: t.TempDir()}).Has(t.Context(), head); err == nil {
		t.Error("that is not a repository")
	}
	v, base := f.started(f.clone())
	for commit, want := range map[string]bool{base: true, strings.Repeat("0", len(head)-1) + "1": false} {
		if got, err := v.Has(t.Context(), commit); got != want || err != nil {
			t.Errorf("checkout: %s: %v, %v", commit, got, err)
		}
	}
	if _, err := v.Has(t.Context(), "HEAD"); err == nil {
		t.Error("HEAD is not a hash")
	}
}

func TestCloneTakesOwnersIdentity(t *testing.T) {
	f := newFixture(t)
	git(t, f.root, "config", "--global", "gpg.program", "global-gpg")
	signer := filepath.Join(f.root, "signer")
	// Stands in for gpg: any signature will do.
	writeScript(t, signer, "echo '[GNUPG:] SIG_CREATED ' >&2; cat >/dev/null; echo fake signature\n")
	included := filepath.Join(f.root, "work.gitconfig")
	writeFile(t, included, "[user]\n\temail = work@example.com\n[gpg]\n\tprogram = "+signer+"\n[commit]\n\tgpgSign\n")
	ownerDir, err := filepath.EvalSymlinks(f.owner.Dir)
	if err != nil {
		t.Fatal(err)
	}
	git(t, f.root, "config", "--global", "includeIf.gitdir:"+ownerDir+"/.path", included)
	git(t, f.owner.Dir, "config", "user.name", "Local\nName")
	git(t, f.owner.Dir, "config", "user.signingKey", "-key")

	c := f.clone()
	local := func(key string) string {
		t.Helper()
		out, _ := exec.Command("git", "-C", c.Dir, "config", "--local", "--get-all", key).Output()
		return strings.TrimSuffix(string(out), "\n")
	}
	want := func(values map[string]string) {
		t.Helper()
		for key, value := range values {
			if got := local(key); got != value {
				t.Errorf("%s is %q, want %q", key, got, value)
			}
		}
	}
	want(map[string]string{
		"user.name":       "Local\nName",
		"user.email":      "work@example.com",
		"user.signingKey": "-key",
		"gpg.program":     signer,
		"commit.gpgSign":  "true",
		"gpg.format":      "",
		"core.pager":      "",
	})

	git(t, f.owner.Dir, "config", "user.name", "New Name")
	git(t, f.owner.Dir, "config", "--unset", "user.signingKey")
	git(t, f.owner.Dir, "config", "gpg.ssh.defaultKeyCommand", "cmd")
	git(t, c.Dir, "config", "user.email", "builder@example.com")
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("a.txt", "a\n")
	f.fetch()
	// A checkout has those of now.
	v, _ := f.merged(c)
	merge := git(t, v.Dir, "cat-file", "commit", "HEAD")
	if !strings.Contains(merge, "author New Name <work@example.com>") || !strings.Contains(merge, "fake signature") {
		t.Errorf("merge commit:\n%s", merge)
	}
}

func TestRemoveStaleLocks(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	locks := []string{"index.lock", "HEAD.lock", "refs/factory/base.lock", "refs/heads/" + job + ".lock"}
	for _, lock := range locks {
		writeFile(t, filepath.Join(c.Dir, ".git", lock), "")
	}
	if err := c.RemoveStaleLocks(); err != nil {
		t.Fatal(err)
	}
	for _, lock := range locks {
		if _, err := os.Lstat(filepath.Join(c.Dir, ".git", lock)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", lock, err)
		}
	}

	// Nothing else goes, and no link is followed.
	outside := filepath.Join(f.root, "outside")
	writeFile(t, filepath.Join(outside, "x.lock"), "")
	writeFile(t, filepath.Join(c.Dir, "yarn.lock"), "")
	for _, name := range []string{"refs/heads/kept.lock.x", "x.lock", "refs/heads/dir.lock/x"} {
		writeFile(t, filepath.Join(c.Dir, ".git", name), "")
	}
	for name, target := range map[string]string{"refs/out": outside, "refs/in": c.Dir, "refs/heads/out.lock": filepath.Join(outside, "x.lock"), "index.lock": "x.lock"} {
		if err := os.Symlink(target, filepath.Join(c.Dir, ".git", name)); err != nil {
			t.Fatal(err)
		}
	}
	before, beforeOutside := snapshot(t, c.Dir), snapshot(t, outside)
	if err := c.RemoveStaleLocks(); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, c.Dir); !maps.Equal(before, after) {
		t.Errorf("before:\n%q\nafter:\n%q", before, after)
	}
	for _, name := range []string{".git/refs", ".git"} {
		for _, target := range []string{c.Dir, outside} {
			path := filepath.Join(c.Dir, name)
			if err := errors.Join(os.RemoveAll(path), os.Symlink(target, path)); err != nil {
				t.Fatal(err)
			}
			if err := c.RemoveStaleLocks(); !errors.Is(err, ErrClone) {
				t.Errorf("%s linked to %s: %v", name, target, err)
			}
		}
	}
	readFile(t, filepath.Join(c.Dir, "yarn.lock"))
	if after := snapshot(t, outside); !maps.Equal(beforeOutside, after) {
		t.Errorf("before:\n%q\nafter:\n%q", beforeOutside, after)
	}
	for _, missing := range []string{".git", ".git/refs"} {
		c := &Clone{Dir: filepath.Join(f.root, "broken")}
		if err := os.MkdirAll(filepath.Join(c.Dir, filepath.Dir(missing)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := c.RemoveStaleLocks(); !errors.Is(err, ErrClone) {
			t.Errorf("no %s: %v", missing, err)
		}
	}
}

func TestShowAtReadsThatCommit(t *testing.T) {
	f := newFixture(t)
	old := git(t, f.owner.Dir, "rev-parse", "origin/main")
	f.upstream(".factory.yml", "base: newer\n")
	f.fetch()
	got, err := f.owner.ShowAt(t.Context(), old, ".factory.yml")
	if err != nil || string(got) != "base: main\n" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := f.owner.ShowAt(t.Context(), old, "missing"); !errors.Is(err, ErrNoFile) {
		t.Errorf("err = %v", err)
	}
	if _, err := f.owner.ShowAt(t.Context(), "main", ".factory.yml"); err == nil {
		t.Error("a branch is not a commit")
	}
	if _, err := f.owner.ShowAt(t.Context(), old, "../x"); err == nil {
		t.Error("no error")
	}
}

// expiring returns a context that ends with context.DeadlineExceeded when
// expire is called, as one whose deadline passes does, or with its parent.
// It lets a test wait for a command to be ready before timing it out.
func expiring(parent context.Context) (ctx context.Context, expire func()) {
	inner, cancel := context.WithCancelCause(parent)
	return &expiringContext{inner}, func() { cancel(context.DeadlineExceeded) }
}

type expiringContext struct{ context.Context }

func (e *expiringContext) Err() error {
	if e.Context.Err() != nil && errors.Is(context.Cause(e.Context), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return e.Context.Err()
}

// unauthorizedRemote makes the owner's origin a server that wants credentials.
func unauthorizedRemote(t *testing.T, f *fixture) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("no_proxy", "*")
	git(t, f.owner.Dir, "config", "remote.origin.url", srv.URL+"/org/thing.git")
}

// credentialPrompt makes a fetch ask program for credentials.
func credentialPrompt(t *testing.T, f *fixture, program string) func(context.Context) error {
	t.Helper()
	unauthorizedRemote(t, f)
	git(t, f.root, "config", "--global", "credential.helper", "!'"+program+"'")
	return func(ctx context.Context) error { return f.owner.Fetch(ctx, "main") }
}

// signingPrompt makes a merge ask program to sign the commit.
func signingPrompt(t *testing.T, f *fixture, program string) func(context.Context) (*Conflict, error) {
	t.Helper()
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("a.txt", "a\n")
	f.fetch()
	git(t, f.root, "config", "--global", "commit.gpgSign", "true")
	git(t, f.root, "config", "--global", "gpg.program", program)
	v, base := f.started(c)
	return func(ctx context.Context) (*Conflict, error) { return v.Merge(ctx, base, "Merge branch 'main'") }
}

// A command that hangs ends on its own timeout, although the caller's context
// never ends, and is not blamed on the job's clone.
func TestGitOwnTimeout(t *testing.T) {
	old := gitTimeout
	t.Cleanup(func() { gitTimeout = old })
	check := func(t *testing.T, start time.Time, err error, subcommand string) {
		t.Helper()
		if !errors.Is(err, proc.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, context.Canceled) || errors.Is(err, ErrClone) || !strings.Contains(err.Error(), subcommand) {
			t.Errorf("got %v, want its own timeout naming %s", err, subcommand)
		}
		if took := time.Since(start); took < 5*time.Second || took > 13*time.Second {
			t.Errorf("took %v", took)
		}
	}
	t.Run("credential helper", func(t *testing.T) {
		f := newFixture(t)
		path := filepath.Join(f.root, "prompt")
		writeScript(t, path, "exec sleep 60\n")
		fetch := credentialPrompt(t, f, path)
		gitTimeout = 5 * time.Second
		start := time.Now()
		check(t, start, fetch(t.Context()), "fetch")
	})
	t.Run("commit signing", func(t *testing.T) {
		f := newFixture(t)
		path := filepath.Join(f.root, "prompt")
		writeScript(t, path, "exec sleep 60\n")
		merge := signingPrompt(t, f, path)
		gitTimeout = 5 * time.Second
		start := time.Now()
		conflict, err := merge(t.Context())
		if conflict != nil {
			t.Errorf("%+v", conflict)
		}
		check(t, start, err, "merge")
	})
}

func TestGitNeverPrompts(t *testing.T) {
	// prompt is a program that waits for an answer nobody will give.
	// ready waits until it runs, wantKilled until it has been killed.
	prompt := func(t *testing.T, f *fixture) (path string, ready, wantKilled func() int) {
		path, pidFile := filepath.Join(f.root, "prompt"), filepath.Join(f.root, "prompt.pid")
		writeScript(t, path, "echo $$ >'"+pidFile+"'; exec sleep 60\n")
		ready = func() int {
			t.Helper()
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				b, _ := os.ReadFile(pidFile)
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && strings.HasSuffix(string(b), "\n") {
					return pid
				}
				if time.Now().After(end) {
					t.Fatal("the prompting program never ran")
				}
			}
		}
		wantKilled = func() int {
			t.Helper()
			pid := ready()
			for end := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					syscall.Kill(pid, syscall.SIGKILL)
					t.Fatal("the prompting program is still running")
				}
			}
			return pid
		}
		return path, ready, wantKilled
	}
	// timedOut runs call until the prompting program is running, then times
	// it out. A timeout fixed in advance could pass before git got that far.
	timedOut := func(t *testing.T, ready func() int, call func(context.Context) error) (time.Time, error) {
		ctx, expire := expiring(t.Context())
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		ready()
		start := time.Now()
		expire()
		return start, <-done
	}
	wantTimeout := func(t *testing.T, start time.Time, err error, subcommand string) {
		t.Helper()
		if !errors.Is(err, proc.ErrTimeout) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), subcommand) {
			t.Errorf("got %v, want a timeout naming %s", err, subcommand)
		}
		if took := time.Since(start); took > 8*time.Second {
			t.Errorf("took %v", took)
		}
	}

	t.Run("no credential helper", func(t *testing.T) {
		f := newFixture(t)
		unauthorizedRemote(t, f)
		err := f.owner.Reachable(t.Context())
		if err == nil || errors.Is(err, proc.ErrTimeout) || !strings.Contains(err.Error(), "ls-remote") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("credential helper", func(t *testing.T) {
		f := newFixture(t)
		path, ready, wantKilled := prompt(t, f)
		fetch := credentialPrompt(t, f, path)
		start, err := timedOut(t, ready, fetch)
		wantTimeout(t, start, err, "fetch")
		wantKilled()
	})
	t.Run("commit signing", func(t *testing.T) {
		f := newFixture(t)
		path, ready, wantKilled := prompt(t, f)
		merge := signingPrompt(t, f, path)
		var conflict *Conflict
		start, err := timedOut(t, ready, func(ctx context.Context) (err error) {
			conflict, err = merge(ctx)
			return err
		})
		if conflict != nil {
			t.Errorf("%+v", conflict)
		}
		wantTimeout(t, start, err, "merge")
		wantKilled()
	})
}

// With these set, git would work on another repository than the given one.
func TestRedirectedGitIsRefused(t *testing.T) {
	f := newFixture(t)
	for _, name := range redirecting {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, filepath.Join(f.owner.Dir, ".git"))
			if _, err := f.owner.RepoID(t.Context()); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// What the owner's repo keeps of a job goes with the job, and nothing else.
func TestForget(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	if err := f.push(c); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.FetchBranch(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	head := git(t, f.owner.Dir, "rev-parse", "HEAD")
	git(t, f.owner.Dir, "update-ref", jobRefs+"factory/2-other", head)
	// As a push that was killed leaves its worktree, and the owner's own,
	// whose directory is only away.
	from, away := filepath.Join(f.root, "verify"), filepath.Join(f.root, "away")
	for _, tree := range []string{from + pushSuffix, away} {
		git(t, f.owner.Dir, "worktree", "add", "--quiet", "--detach", tree)
		if err := os.RemoveAll(tree); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := f.owner.Forget(t.Context(), job, from); err != nil {
			t.Fatal(err)
		}
	}
	if refs := git(t, f.owner.Dir, "for-each-ref", "--format=%(refname)", "refs/factory/"); refs != jobRefs+"factory/2-other" {
		t.Errorf("refs:\n%s", refs)
	}
	if trees := git(t, f.owner.Dir, "worktree", "list", "--porcelain"); strings.Contains(trees, pushSuffix) || !strings.Contains(trees, "away") {
		t.Errorf("worktrees:\n%s", trees)
	}
	if err := f.owner.Forget(t.Context(), "-x", from); err == nil {
		t.Error("Forget accepts -x")
	}
}

// What someone else pushed to a job's branch is kept in the owner's repo,
// for a checkout to take.
func TestFetchBranch(t *testing.T) {
	f := newFixture(t)
	git(t, f.other, "commit", "--quiet", "--allow-empty", "-m", "theirs")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/"+job)
	theirs := git(t, f.other, "rev-parse", "HEAD")
	got, err := f.owner.FetchBranch(t.Context(), job)
	if err != nil || got != theirs {
		t.Fatalf("FetchBranch %q, %v; want %s", got, err, theirs)
	}
	if kept := git(t, f.owner.Dir, "rev-parse", originRefs+job); kept != theirs {
		t.Errorf("kept %s", kept)
	}
	v := f.checkout()
	if err := v.FetchOrigin(t.Context(), f.owner, theirs); err != nil {
		t.Fatal(err)
	}
	if kept := git(t, v.Dir, "rev-parse", originRef); kept != theirs {
		t.Errorf("the checkout has %s", kept)
	}
	if _, err := f.owner.FetchBranch(t.Context(), "-x"); err == nil {
		t.Error("FetchBranch accepts -x")
	}
	if err := v.FetchOrigin(t.Context(), f.owner, "HEAD"); err == nil {
		t.Error("FetchOrigin accepts HEAD")
	}
}

// The same repository has the same ID, however origin reaches it.
func TestRepoIDIgnoresHowOriginIsReached(t *testing.T) {
	f := newFixture(t)
	id := func(url string) string {
		t.Helper()
		git(t, f.owner.Dir, "config", "remote.origin.url", url)
		id, err := f.owner.RepoID(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	want := id("https://git.example.com/org/thing.git")
	if !strings.HasPrefix(want, "thing-") {
		t.Errorf("ID %q", want)
	}
	for _, url := range []string{
		"https://git.example.com/org/thing",
		"https://git.example.com/org/thing/",
		"https://git.example.com/org/thing.git/",
		"https://me:hunter2@Git.Example.COM/org/thing.git",
		"http://git.example.com:8080/org/thing.git",
		"ssh://git@git.example.com/org/thing.git",
		"ssh://git@GIT.example.com:22/org/thing",
		"git@git.example.com:org/thing.git",
		"git.example.com:org/thing",
		"git@git.example.com:/org/thing.git",
	} {
		if got := id(url); got != want {
			t.Errorf("%s: ID %q, want %q", url, got, want)
		}
	}
	for _, url := range []string{
		"https://git.example.com/org/other.git",
		"https://git.example.com/team/thing.git",
		"https://other.example.com/org/thing.git",
		"git@git.example.com:thing.git",
	} {
		if got := id(url); got == want {
			t.Errorf("%s: ID %q, the same as that of another repository", url, got)
		}
	}
}

// BaseCommit is origin/<base> as it was last fetched, not as origin has it.
func TestBaseCommit(t *testing.T) {
	f := newFixture(t)
	fetched := git(t, f.owner.Dir, "rev-parse", "refs/remotes/origin/main")
	commit(t, f.other, "a.txt", "a\n")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:main")
	if got, err := f.owner.BaseCommit(t.Context(), "main"); err != nil || got != fetched {
		t.Errorf("BaseCommit = %q, %v, want %s", got, err, fetched)
	}
	if err := f.owner.Fetch(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.owner.BaseCommit(t.Context(), "main"); err != nil || got != git(t, f.other, "rev-parse", "HEAD") {
		t.Errorf("BaseCommit after the fetch = %q, %v", got, err)
	}
	for _, base := range []string{"none", "-x", "a..b"} {
		if got, err := f.owner.BaseCommit(t.Context(), base); err == nil {
			t.Errorf("BaseCommit(%q) = %q", base, got)
		}
	}
}

// countingLock is an owner lock that counts. A holder that is not alone is
// counted as an overlap.
type countingLock struct {
	sem  chan struct{}
	mu   sync.Mutex
	held int
	most int
	took int
}

func newCountingLock() *countingLock { return &countingLock{sem: make(chan struct{}, 1)} }

func (l *countingLock) lock(ctx context.Context) (func(), error) {
	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	l.mu.Lock()
	l.held++
	l.took++
	l.most = max(l.most, l.held)
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.held--
			l.mu.Unlock()
			<-l.sem
		})
	}, nil
}

// Git refuses the second writer of a ref in the owner's repo, so the calls
// that write there take its lock, and wait for each other.
func TestOwnerRepoIsWrittenByOneAtATime(t *testing.T) {
	const workers = 8
	f := newFixture(t)
	lock := newCountingLock()
	f.owner.Lock = lock.lock
	type work struct {
		from, commit, branch string
	}
	var jobs []work
	for i := range workers {
		c, err := f.owner.Clone(t.Context(), filepath.Join(f.root, fmt.Sprintf("clone-%d", i)), "main", job)
		if err != nil {
			t.Fatal(err)
		}
		commit(t, c.Dir, fmt.Sprintf("file-%d", i), "x\n")
		jobs = append(jobs, work{c.Dir, git(t, c.Dir, "rev-parse", "HEAD"), fmt.Sprintf("factory/%d-thing", i)})
	}
	lock.took = 0

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)
	for i, w := range jobs {
		wg.Go(func() {
			ctx := t.Context()
			for range 3 {
				if err := f.owner.Fetch(ctx, "main"); err != nil {
					errs <- fmt.Errorf("worker %d: Fetch: %w", i, err)
					return
				}
				v, err := f.owner.NewCheckout(ctx, filepath.Join(f.root, fmt.Sprintf("checkout-%d-%s", i, strconv.FormatInt(time.Now().UnixNano(), 36))))
				if err != nil {
					errs <- fmt.Errorf("worker %d: NewCheckout: %w", i, err)
					return
				}
				if _, err := v.FetchBase(ctx, f.owner, "main"); err != nil {
					errs <- fmt.Errorf("worker %d: FetchBase: %w", i, err)
					return
				}
			}
			if err := f.owner.Push(ctx, w.from, w.commit, w.branch, ""); err != nil {
				errs <- fmt.Errorf("worker %d: Push: %w", i, err)
				return
			}
			if _, err := f.owner.FetchBranch(ctx, w.branch); err != nil {
				errs <- fmt.Errorf("worker %d: FetchBranch: %w", i, err)
				return
			}
			if err := f.owner.Forget(ctx, w.branch, w.from); err != nil {
				errs <- fmt.Errorf("worker %d: Forget: %w", i, err)
			}
		})
	}
	go func() {
		wg.Wait()
		close(stop)
	}()
	for n := 0; ; n++ {
		select {
		case <-stop:
			close(errs)
			for err := range errs {
				t.Error(err)
			}
			if lock.most != 1 {
				t.Errorf("%d holders at once, want 1", lock.most)
			}
			if lock.held != 0 {
				t.Errorf("%d holders left", lock.held)
			}
			// Each Fetch, FetchBase, FetchBranch and Forget takes it once, and
			// a Push twice: to make its worktree and to remove it.
			if want := workers * (3*2 + 2 + 1 + 1); lock.took != want {
				t.Errorf("the lock was taken %d times, want %d", lock.took, want)
			}
			for _, w := range jobs {
				if got := git(t, f.origin, "rev-parse", "refs/heads/"+w.branch); got != w.commit {
					t.Errorf("origin has %s at %s, want %s", w.branch, got, w.commit)
				}
			}
			return
		default:
			f.upstream(fmt.Sprintf("upstream-%d", n), "y\n")
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// The owner's hooks may take minutes, so the lock is not held for git push.
func TestPushDoesNotHoldTheLockForTheHooks(t *testing.T) {
	f := newFixture(t)
	lock := newCountingLock()
	f.owner.Lock = lock.lock
	started, proceed := filepath.Join(f.root, "hook-started"), filepath.Join(f.root, "hook-proceed")
	writeScript(t, filepath.Join(f.owner.Dir, ".git", "hooks", "pre-push"),
		"touch '"+started+"'\nwhile [ ! -e '"+proceed+"' ]; do sleep 0.05; done\n")
	c := f.clone()
	pushed := make(chan error, 1)
	go func() { pushed <- f.push(c) }()

	deadline := time.Now().Add(30 * time.Second)
	for _, err := os.Stat(started); err != nil; _, err = os.Stat(started) {
		if time.Now().After(deadline) {
			t.Fatal("the hook did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fetched := make(chan error, 1)
	go func() { fetched <- f.owner.Fetch(t.Context(), "main") }()
	select {
	case err := <-fetched:
		if err != nil {
			t.Errorf("Fetch while the hook waits: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("Fetch waits for the hook of a push")
	}
	writeFile(t, proceed, "")
	if err := <-pushed; err != nil {
		t.Errorf("push: %v", err)
	}
	if lock.held != 0 {
		t.Errorf("%d holders left", lock.held)
	}
}
