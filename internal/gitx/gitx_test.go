package gitx

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

// hermetic keeps the developer's git configuration out of the test.
func hermetic(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	global := filepath.Join(home, "global.gitconfig")
	system := filepath.Join(home, "system.gitconfig")
	writeFile(t, global, "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n\ttemplateDir =\n")
	writeFile(t, system, "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	for _, name := range append([]string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ASKPASS", "SSH_ASKPASS"}, redirecting...) {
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

func wantNoMerge(t *testing.T, c *Clone) {
	t.Helper()
	if status := git(t, c.Dir, "status", "--porcelain"); status != "" {
		t.Errorf("tree is not clean:\n%s", status)
	}
	if _, err := os.Stat(filepath.Join(c.Dir, ".git", "MERGE_HEAD")); err == nil {
		t.Error("a merge is in progress")
	}
}

func TestRepoIDAndOriginHost(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ url, hashed, name, host string }{
		{"https://git.example.com/org/thing.git", "https://git.example.com/org/thing.git", "thing", "git.example.com"},
		{"https://git.example.com/org/thing", "https://git.example.com/org/thing", "thing", "git.example.com"},
		{"https://git.example.com:8443/org/thing/", "https://git.example.com:8443/org/thing/", "thing", "git.example.com"},
		{"https://me:hunter2@git.example.com/org/thing.git", "https://git.example.com/org/thing.git", "thing", "git.example.com"},
		{"https://me:p@ss@git.example.com/org/thing.git", "https://git.example.com/org/thing.git", "thing", "git.example.com"},
		{"ssh://git@git.example.com:2222/org/thing.git", "ssh://git.example.com:2222/org/thing.git", "thing", "git.example.com"},
		{"ssh://git@[2001:db8::1]:2222/org/thing.git", "ssh://[2001:db8::1]:2222/org/thing.git", "thing", "2001:db8::1"},
		{"git@git.example.com:org/thing.git", "git.example.com:org/thing.git", "thing", "git.example.com"},
		{"git@git.example.com:thing.git", "git.example.com:thing.git", "thing", "git.example.com"},
		{"git@git.example.com:org/a thing:x.git", "git.example.com:org/a thing:x.git", "a-thing-x", "git.example.com"},
		{"https://git.example.com/org/..", "https://git.example.com/org/..", "..", "git.example.com"},
		{"https://git.example.com", "https://git.example.com", "git.example.com", "git.example.com"},
		{"/srv/git/thing.git", "/srv/git/thing.git", "thing", ""},
		{"file:///srv/git/thing.git", "file:///srv/git/thing.git", "thing", ""},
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

	git(t, f.owner.Dir, "remote", "remove", "origin")
	if id, err := f.owner.RepoID(t.Context()); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("no origin: %q, %v", id, err)
	}
}

func TestErrorsHideCredentials(t *testing.T) {
	f := newFixture(t)
	t.Setenv("no_proxy", "*")
	for _, url := range []string{
		"https://me:hunter2@127.0.0.1:1/org/thing.git",
		"https://hunter2@127.0.0.1:1/org/thing.git",
		"https://me:hunter2@[bad/org/thing.git",
		"nosuch://me:hunter2@127.0.0.1/org/thing.git",
		"file://me:hunter2@host/no/such/thing.git",
	} {
		git(t, f.owner.Dir, "config", "remote.origin.url", url)
		_, hostErr := f.owner.OriginHost(t.Context())
		err := f.owner.Reachable(t.Context())
		if err == nil || strings.Contains(fmt.Sprint(err, hostErr), "hunter2") {
			t.Errorf("%s: %v, %v", url, err, hostErr)
		}
	}
	got := redact("fatal: 'https://me:p@hunter2@h/x' and ssh://hunter2@h:1/y (git@h:z) https://h/@scope\n")
	if want := "fatal: 'https://h/x' and ssh://h:1/y (git@h:z) https://h/@scope\n"; got != want {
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
		"directory":   {t.Context(), f.owner, "main", "dir"},
		"symlink":     {t.Context(), f.owner, "main", "link"},
	} {
		got, err := tc.o.Show(tc.ctx, tc.base, tc.path)
		if err == nil || errors.Is(err, ErrNoFile) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestCloneHasNoRemote(t *testing.T) {
	f := newFixture(t)
	f.upstream("new.txt", "new\n")
	f.fetch()
	c := f.clone()
	if remotes := git(t, c.Dir, "remote"); remotes != "" {
		t.Errorf("remotes: %q", remotes)
	}
	branch, err := c.Branch(t.Context())
	if err != nil || branch != job {
		t.Errorf("branch %q, %v", branch, err)
	}
	head, err := c.Head(t.Context())
	if want := git(t, f.origin, "rev-parse", "main"); err != nil || head != want {
		t.Errorf("HEAD %q, %v; want %q", head, err, want)
	}
	if got := readFile(t, filepath.Join(c.Dir, "new.txt")); got != "new\n" {
		t.Errorf("new.txt: %q", got)
	}
	if ahead, err := c.CommitsAhead(t.Context()); err != nil || ahead != 0 {
		t.Errorf("%d commits ahead, %v", ahead, err)
	}
	if dirty, err := c.Dirty(t.Context()); err != nil || dirty != "" {
		t.Errorf("dirty %q, %v", dirty, err)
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
	if err := (Owner{Dir: linked}).Push(t.Context(), c, job); err != nil {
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
	if err := (Owner{Dir: "owner"}).Push(t.Context(), c, job); err != nil {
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
	c := f.clone()
	ctx := t.Context()
	for _, name := range []string{"", "-f", "--upload-pack=touch x", "a:refs/heads/main", "a b", "a..b", "a@{1}", "+a*"} {
		_, showErr := f.owner.Show(ctx, name, ".factory.yml")
		_, baseErr := f.owner.Clone(ctx, filepath.Join(f.root, "x"), name, job)
		_, branchErr := f.owner.Clone(ctx, filepath.Join(f.root, "x"), "main", name)
		_, syncErr := c.SyncBase(ctx, f.owner, name)
		for i, err := range []error{f.owner.Fetch(ctx, name), showErr, baseErr, branchErr, syncErr, f.owner.Push(ctx, c, name)} {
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
	if conflict, err := c.SyncBase(t.Context(), f.owner, "main"); conflict || err != nil {
		t.Fatal(conflict, err)
	}
	if err := f.owner.Push(t.Context(), c, job); err != nil {
		t.Fatal(err)
	}
	if after := state(); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
	head, err := c.Head(t.Context())
	if got := git(t, f.origin, "rev-parse", "refs/heads/"+job); err != nil || got != head {
		t.Errorf("pushed %s, want %s (%v)", got, head, err)
	}
	if tags := git(t, f.origin, "tag"); tags != "v1" {
		t.Errorf("origin tags: %q", tags)
	}
}

func TestSyncBase(t *testing.T) {
	f := newFixture(t)
	c := f.clone()

	f.upstream("a.txt", "a\n")
	f.fetch()
	if conflict, err := c.SyncBase(t.Context(), f.owner, "main"); conflict || err != nil {
		t.Fatal(conflict, err)
	}
	if ahead, err := c.CommitsAhead(t.Context()); err != nil || ahead != 0 {
		t.Errorf("after a fast-forward: %d ahead, %v", ahead, err)
	}

	// Owners may have configured either of these; neither may decide
	// whether a base that moved can be merged.
	git(t, f.root, "config", "--global", "merge.ff", "only")
	git(t, f.root, "config", "--global", "core.editor", "false")
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("c.txt", "c\n")
	f.fetch()
	writeFile(t, filepath.Join(c.Dir, "untracked.txt"), "kept\n")
	for range 2 {
		if conflict, err := c.SyncBase(t.Context(), f.owner, "main"); conflict || err != nil {
			t.Fatal(conflict, err)
		}
		if ahead, err := c.CommitsAhead(t.Context()); err != nil || ahead != 2 {
			t.Errorf("after a merge: %d ahead, %v", ahead, err)
		}
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "untracked.txt"} {
		readFile(t, filepath.Join(c.Dir, name))
	}
	if got := git(t, c.Dir, "log", "-1", "--format=%s"); got != "Merge branch 'main'" {
		t.Errorf("merge message %q", got)
	}
}

func TestSyncBaseConflict(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "a.txt", "ours\n")
	commit(t, c.Dir, "removed-there.txt", "x\n")
	head := git(t, c.Dir, "rev-parse", "HEAD")
	f.upstream("a.txt", "theirs\n")
	f.upstream("removed-there.txt/now-a-dir", "x\n")
	f.fetch()
	// A recorded resolution must not turn the conflict into something else.
	git(t, f.root, "config", "--global", "rerere.enabled", "true")
	git(t, f.root, "config", "--global", "rerere.autoUpdate", "true")
	for range 2 {
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if !conflict || err != nil {
			t.Fatalf("conflict=%v, %v", conflict, err)
		}
		wantNoMerge(t, c)
	}
	if got := git(t, c.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
}

func TestSyncBaseReusedResolutionIsStillConflict(t *testing.T) {
	f := newFixture(t)
	git(t, f.root, "config", "--global", "rerere.enabled", "true")
	git(t, f.root, "config", "--global", "rerere.autoUpdate", "true")
	c := f.clone()
	commit(t, c.Dir, "a.txt", "ours\n")
	f.upstream("a.txt", "theirs\n")
	f.fetch()
	if conflict, err := c.SyncBase(t.Context(), f.owner, "main"); !conflict || err != nil {
		t.Fatal(conflict, err)
	}
	// The builder resolves it, then throws the merge away.
	cmd := exec.Command("git", "merge", "refs/factory/base")
	cmd.Dir = c.Dir
	if cmd.Run() == nil {
		t.Fatal("expected a conflict")
	}
	commit(t, c.Dir, "a.txt", "both\n")
	git(t, c.Dir, "reset", "--quiet", "--hard", "HEAD^")

	conflict, err := c.SyncBase(t.Context(), f.owner, "main")
	if !conflict || err != nil {
		t.Fatalf("conflict=%v, %v", conflict, err)
	}
	wantNoMerge(t, c)
}

func TestSyncBaseFailure(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *Clone) {
		f := newFixture(t)
		c := f.clone()
		commit(t, c.Dir, "b.txt", "b\n")
		f.upstream("a.txt", "a\n")
		f.fetch()
		return f, c
	}
	t.Run("hook refuses", func(t *testing.T) {
		f, c := setup(t)
		hooks := filepath.Join(f.root, "hooks")
		git(t, f.root, "config", "--global", "core.hooksPath", hooks)
		writeScript(t, filepath.Join(hooks, "pre-merge-commit"), "echo not today >&2; exit 1\n")
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if conflict || err == nil || !strings.Contains(err.Error(), "not today") {
			t.Errorf("conflict=%v, %v", conflict, err)
		}
		wantNoMerge(t, c)
	})
	t.Run("untracked file in the way", func(t *testing.T) {
		f, c := setup(t)
		writeFile(t, filepath.Join(c.Dir, "a.txt"), "mine\n")
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if conflict || err == nil {
			t.Errorf("conflict=%v, %v", conflict, err)
		}
		if got := readFile(t, filepath.Join(c.Dir, "a.txt")); got != "mine\n" {
			t.Errorf("untracked file is now %q", got)
		}
	})
	t.Run("uncommitted changes are kept", func(t *testing.T) {
		f, c := setup(t)
		writeFile(t, filepath.Join(c.Dir, "b.txt"), "edited\n")
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if conflict || err == nil || !strings.Contains(err.Error(), "b.txt") {
			t.Errorf("conflict=%v, %v", conflict, err)
		}
		if got := readFile(t, filepath.Join(c.Dir, "b.txt")); got != "edited\n" {
			t.Errorf("b.txt is now %q", got)
		}
	})
	t.Run("merge left in progress", func(t *testing.T) {
		f, c := setup(t)
		git(t, c.Dir, "fetch", "--quiet", f.origin, "main")
		git(t, c.Dir, "merge", "--quiet", "--no-ff", "--no-commit", "--strategy=ours", "FETCH_HEAD")
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if conflict || err == nil {
			t.Errorf("conflict=%v, %v", conflict, err)
		}
		wantNoMerge(t, c)
	})
	t.Run("cancelled", func(t *testing.T) {
		f, c := setup(t)
		started := filepath.Join(f.root, "started")
		signer := filepath.Join(f.root, "signer")
		writeScript(t, signer, "echo $$ >'"+started+"'; exec sleep 60\n")
		git(t, f.root, "config", "--global", "commit.gpgSign", "true")
		git(t, f.root, "config", "--global", "gpg.program", signer)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					cancel()
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		conflict, err := c.SyncBase(ctx, f.owner, "main")
		if conflict || !errors.Is(err, context.Canceled) || errors.Is(err, proc.ErrTimeout) {
			t.Errorf("conflict=%v, %v", conflict, err)
		}
		wantNoMerge(t, c)
	})
}

func TestTreeState(t *testing.T) {
	f := newFixture(t)
	f.upstream(".gitignore", "*.cache\n")
	f.fetch()
	c := f.clone()
	ctx := t.Context()
	// A builder's own settings must not hide anything.
	git(t, c.Dir, "config", "status.showUntrackedFiles", "no")
	check := func(dirty, tracked string) {
		t.Helper()
		if got, err := c.Dirty(ctx); err != nil || got != dirty {
			t.Errorf("Dirty %q, %v; want %q", got, err, dirty)
		}
		if got, err := c.TrackedChanges(ctx); err != nil || got != tracked {
			t.Errorf("TrackedChanges %q, %v; want %q", got, err, tracked)
		}
	}
	writeFile(t, filepath.Join(c.Dir, "x.cache"), "")
	check("", "")

	writeFile(t, filepath.Join(c.Dir, "coverage.out"), "")
	writeFile(t, filepath.Join(c.Dir, "out", "deep", "file"), "")
	git(t, c.Dir, "init", "--quiet", filepath.Join(c.Dir, "nested"))
	writeFile(t, filepath.Join(c.Dir, "nested", "file"), "")
	check("?? coverage.out\n?? nested/\n?? out/", "")

	if err := c.CleanUntracked(ctx); err != nil {
		t.Fatal(err)
	}
	check("", "")
	if _, err := os.Stat(filepath.Join(c.Dir, "x.cache")); err != nil {
		t.Errorf("ignored file: %v", err)
	}

	writeFile(t, filepath.Join(c.Dir, "Taskfile.yml"), "edited\n")
	check(" M Taskfile.yml", " M Taskfile.yml")
	if err := c.CleanUntracked(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(c.Dir, "Taskfile.yml")); got != "edited\n" {
		t.Errorf("CleanUntracked changed a tracked file to %q", got)
	}
	git(t, c.Dir, "add", "Taskfile.yml")
	check("M  Taskfile.yml", "M  Taskfile.yml")
}

// Clone commands discard files, so they must never act on a repository
// that merely contains the clone's directory.
func TestCloneNeverUsesEnclosingRepo(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.owner.Dir, "jobs", "1")
	writeFile(t, filepath.Join(dir, "keep"), "x")
	if err := (&Clone{Dir: dir}).CleanUntracked(t.Context()); err == nil {
		t.Error("no error")
	}
	readFile(t, filepath.Join(dir, "keep"))
}

func TestBranchOfDetachedHead(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, c.Dir, "tag", job) // makes the short branch name ambiguous
	if branch, err := c.Branch(t.Context()); err != nil || branch != job {
		t.Errorf("got %q, %v", branch, err)
	}
	git(t, c.Dir, "checkout", "--quiet", "--detach")
	if branch, err := c.Branch(t.Context()); err != nil || branch != "" {
		t.Errorf("detached: %q, %v", branch, err)
	}
}

func TestChangedPathsSeesRenameSource(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, f.root, "config", "--global", "diff.renames", "copies")
	if paths, err := c.ChangedPaths(t.Context()); err != nil || len(paths) != 0 {
		t.Errorf("nothing changed, got %q, %v", paths, err)
	}
	git(t, c.Dir, "mv", "Taskfile.yml", "Moved.yml")
	git(t, c.Dir, "commit", "--quiet", "-m", "rename")
	odd := []string{"with space.txt", "new\nline.txt", "ünï\"code\t.txt"}
	for _, name := range odd {
		commit(t, c.Dir, name, "x\n")
	}
	f.upstream("theirs.txt", "not ours\n")
	f.fetch()
	if conflict, err := c.SyncBase(t.Context(), f.owner, "main"); conflict || err != nil {
		t.Fatal(conflict, err)
	}

	paths, err := c.ChangedPaths(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string{"Moved.yml", "Taskfile.yml"}, odd...)
	slices.Sort(want)
	slices.Sort(paths)
	if !slices.Equal(paths, want) {
		t.Errorf("got %q, want %q", paths, want)
	}
}

func TestDiff(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, f.root, "config", "--global", "color.ui", "always")
	git(t, f.root, "config", "--global", "diff.external", "false")
	t.Setenv("GIT_EXTERNAL_DIFF", "false")
	git(t, c.Dir, "mv", "Taskfile.yml", "Moved.yml")
	git(t, c.Dir, "commit", "--quiet", "-m", "rename")
	commit(t, c.Dir, "-a*.txt", "starred\n")
	commit(t, c.Dir, "-ab.txt", "plain\n")

	all, err := c.Diff(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deleted file mode", "+++ b/Moved.yml\n", "\n-version: 3\n", "\n+version: 3\n", "\n+starred\n", "\n+plain\n"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in:\n%s", want, all)
		}
	}
	some, err := c.Diff(t.Context(), "-a*.txt", "Taskfile.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(some, "+starred\n") || !strings.Contains(some, "-version: 3\n") ||
		strings.Contains(some, "plain") || strings.Contains(some, "Moved.yml") {
		t.Errorf("got:\n%s", some)
	}
	if ahead, err := c.CommitsAhead(t.Context()); err != nil || ahead != 3 {
		t.Errorf("%d commits ahead, %v", ahead, err)
	}
}

func TestPushNeverForces(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	// Configuration that forces a push must not matter.
	git(t, f.owner.Dir, "config", "remote.origin.push", "+refs/factory/jobs/*:refs/heads/*")
	commit(t, c.Dir, "a.txt", "a\n")
	if err := f.owner.Push(t.Context(), c, job); err != nil {
		t.Fatal(err)
	}
	commit(t, c.Dir, "a.txt", "more\n")
	if err := f.owner.Push(t.Context(), c, job); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}

	git(t, f.other, "fetch", "--quiet", "origin", job)
	git(t, f.other, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	commit(t, f.other, "a.txt", "someone else\n")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:refs/heads/"+job)
	remote := git(t, f.origin, "rev-parse", job)
	wantRefused := func(what string) {
		t.Helper()
		if err := f.owner.Push(t.Context(), c, job); err == nil || !strings.Contains(err.Error(), "git push") {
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

func TestGitNeverPrompts(t *testing.T) {
	shortTimeout := func(t *testing.T) {
		old := gitTimeout
		gitTimeout = time.Second
		t.Cleanup(func() { gitTimeout = old })
	}
	// prompt is a program that waits for an answer nobody will give.
	prompt := func(t *testing.T, f *fixture) (path string, wantKilled func()) {
		path, pidFile := filepath.Join(f.root, "prompt"), filepath.Join(f.root, "prompt.pid")
		writeScript(t, path, "echo $$ >'"+pidFile+"'; exec sleep 60\n")
		return path, func() {
			t.Helper()
			pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
			if err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					syscall.Kill(pid, syscall.SIGKILL)
					t.Fatal("the prompting program is still running")
				}
			}
		}
	}
	wantTimeout := func(t *testing.T, start time.Time, err error, subcommand string) {
		t.Helper()
		if !errors.Is(err, proc.ErrTimeout) || !strings.Contains(err.Error(), subcommand) {
			t.Errorf("got %v, want a timeout naming %s", err, subcommand)
		}
		if took := time.Since(start); took > 8*time.Second {
			t.Errorf("took %v", took)
		}
	}
	unauthorized := func(t *testing.T, f *fixture) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		t.Setenv("no_proxy", "*")
		git(t, f.owner.Dir, "config", "remote.origin.url", srv.URL+"/org/thing.git")
	}

	t.Run("no credential helper", func(t *testing.T) {
		f := newFixture(t)
		unauthorized(t, f)
		err := f.owner.Reachable(t.Context())
		if err == nil || errors.Is(err, proc.ErrTimeout) || !strings.Contains(err.Error(), "ls-remote") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("credential helper", func(t *testing.T) {
		f := newFixture(t)
		unauthorized(t, f)
		path, wantKilled := prompt(t, f)
		git(t, f.root, "config", "--global", "credential.helper", "!'"+path+"'")
		shortTimeout(t)
		start := time.Now()
		wantTimeout(t, start, f.owner.Fetch(t.Context(), "main"), "fetch")
		wantKilled()
	})
	t.Run("commit signing", func(t *testing.T) {
		f := newFixture(t)
		c := f.clone()
		commit(t, c.Dir, "b.txt", "b\n")
		f.upstream("a.txt", "a\n")
		f.fetch()
		path, wantKilled := prompt(t, f)
		git(t, f.root, "config", "--global", "commit.gpgSign", "true")
		git(t, f.root, "config", "--global", "gpg.program", path)
		shortTimeout(t)
		start := time.Now()
		conflict, err := c.SyncBase(t.Context(), f.owner, "main")
		if conflict {
			t.Error("reported as a conflict")
		}
		wantTimeout(t, start, err, "merge")
		wantKilled()
		wantNoMerge(t, c)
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
