package gitx

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const piece = "factory/1-piece"

// lent makes a task repository with a task branch, and lends a clone of it.
func (f *fixture) lent() (v *Checkout, c *Clone, head string) {
	f.t.Helper()
	v, _ = f.started(f.clone())
	head = git(f.t, v.Dir, "rev-parse", "HEAD")
	c, err := v.LendClone(f.t.Context(), filepath.Join(f.root, "worker"), piece, head)
	if err != nil {
		f.t.Fatal(err)
	}
	return v, c, head
}

func TestLendCloneWorks(t *testing.T) {
	f := newFixture(t)
	v, c, head := f.lent()
	if got := git(t, c.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if branch, err := c.Branch(); branch != piece || err != nil {
		t.Errorf("branch %q, %v", branch, err)
	}
	if got := git(t, c.Dir, "status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
	if got := git(t, c.Dir, "ls-files"); got != ".factory.yml\nTaskfile.yml" {
		t.Errorf("files:\n%s", got)
	}
	if remotes := git(t, c.Dir, "remote"); remotes != "" {
		t.Errorf("remotes: %q", remotes)
	}

	commit(t, c.Dir, "w.txt", "w\n")
	want := git(t, c.Dir, "rev-parse", "HEAD")
	// The task repository has moved on, so the merge is a real one.
	commit(t, v.Dir, "t.txt", "t\n")
	got, err := v.FetchJob(t.Context(), c, piece)
	if got != want || err != nil {
		t.Fatalf("fetched %s, %v; want %s", got, err, want)
	}
	if conflict, err := v.Merge(t.Context(), got, "Merge piece"); conflict != nil || err != nil {
		t.Fatal(conflict, err)
	}
	if got := git(t, v.Dir, "ls-files"); got != ".factory.yml\nTaskfile.yml\nt.txt\nw.txt" {
		t.Errorf("files:\n%s", got)
	}
	if got := git(t, v.Dir, "rev-list", "--parents", "-1", "HEAD"); len(strings.Fields(got)) != 3 {
		t.Errorf("not a merge: %s", got)
	}
	wantClean(t, v)

	entries, err := os.ReadDir(f.root)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), partialSuffix) {
			t.Errorf("left behind: %s", entry.Name())
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestLendCloneSharesObjects(t *testing.T) {
	f := newFixture(t)
	v, c, _ := f.lent()
	got := strings.TrimSpace(readFile(t, filepath.Join(c.Dir, ".git", "objects", "info", "alternates")))
	want, err := filepath.EvalSymlinks(filepath.Join(v.Dir, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(got); got != want || err != nil {
		t.Errorf("alternates %q, %v; want %q", got, err, want)
	}
	// Its own objects are only what the worker makes.
	if got := git(t, c.Dir, "count-objects", "-v"); !strings.Contains(got, "count: 0\n") {
		t.Errorf("objects:\n%s", got)
	}
}

func TestLendCloneIsSetUpLikeAnOwnersClone(t *testing.T) {
	f := newFixture(t)
	template := filepath.Join(f.root, "template")
	writeScript(t, filepath.Join(template, "hooks", "post-commit"), "touch template-hook\n")
	git(t, f.root, "config", "--global", "init.templateDir", template)
	git(t, f.root, "config", "--global", "core.fsmonitor", "true")
	git(t, f.root, "config", "--global", "gc.auto", "1")
	git(t, f.root, "config", "--global", "maintenance.auto", "true")
	v, _ := f.started(f.clone())
	head := git(t, v.Dir, "rev-parse", "HEAD")
	_, err := v.LendClone(t.Context(), filepath.Join(f.root, "worker"), piece, head)
	if err != nil {
		t.Fatal(err)
	}
	c := &Clone{Dir: filepath.Join(f.root, "worker")}
	for key, want := range map[string]string{"core.fsmonitor": "false", "gc.auto": "0", "maintenance.auto": "false"} {
		if got := git(t, c.Dir, "config", key); got != want {
			t.Errorf("%s is %s", key, got)
		}
	}
	if _, err := os.Lstat(filepath.Join(c.Dir, ".git", "hooks", "post-commit")); err == nil {
		t.Error("the clone has the owner's template")
	}
}

// The identity is the task repository's, which the engine set up, not what the
// owner's global configuration says now.
func TestLendCloneTakesTaskRepositoryIdentity(t *testing.T) {
	f := newFixture(t)
	v := f.checkout()
	git(t, v.Dir, "config", "--local", "user.name", "Task Repo")
	git(t, v.Dir, "config", "--local", "user.signingKey", "-key")
	git(t, f.root, "config", "--global", "user.name", "Changed Globally")
	git(t, f.root, "config", "--global", "user.email", "changed@example.com")
	git(t, f.root, "config", "--global", "gpg.program", "global-gpg")
	git(t, f.root, "config", "--global", "commit.gpgSign", "true")
	if _, err := v.FetchBase(t.Context(), f.owner, "main"); err != nil {
		t.Fatal(err)
	}
	base := git(t, v.Dir, "rev-parse", "refs/factory/base")
	c, err := v.LendClone(t.Context(), filepath.Join(f.root, "worker"), piece, base)
	if err != nil {
		t.Fatal(err)
	}
	local := func(key string) string {
		out, _ := exec.Command("git", "-C", c.Dir, "config", "--local", "--get-all", key).Output()
		return strings.TrimSuffix(string(out), "\n")
	}
	for key, want := range map[string]string{
		"user.name":       "Task Repo",
		"user.email":      "test@example.com",
		"user.signingKey": "-key",
		"gpg.program":     "",
		"commit.gpgSign":  "",
	} {
		if got := local(key); got != want {
			t.Errorf("%s is %q, want %q", key, got, want)
		}
	}
}

// The worker controls its clone, so nothing in it may run when the task
// repository takes its work.
func TestLentCloneRunsNothingOfTheWorker(t *testing.T) {
	f := newFixture(t)
	v, c, _ := f.lent()
	commit(t, c.Dir, "Taskfile.yml", "version: 3\n")
	markers := filepath.Join(f.root, "markers")
	mark := func(name string) string { return "echo " + name + " >> " + markers + "\n" }
	fsmonitor := filepath.Join(f.root, "fsmonitor")
	writeScript(t, fsmonitor, mark("fsmonitor")+"printf '/\\0'\n")
	git(t, c.Dir, "config", "core.fsmonitor", fsmonitor)
	git(t, c.Dir, "config", "core.hooksPath", filepath.Join(c.Dir, ".git", "hooks"))
	for _, hook := range []string{"post-merge", "post-checkout", "post-commit", "pre-merge-commit", "post-rewrite", "reference-transaction"} {
		writeScript(t, filepath.Join(c.Dir, ".git", "hooks", hook), mark(hook))
	}
	filter := filepath.Join(f.root, "filter")
	writeScript(t, filter, mark("filter")+"cat\n")
	git(t, c.Dir, "config", "filter.x.clean", filter)
	git(t, c.Dir, "config", "filter.x.smudge", filter)
	git(t, c.Dir, "config", "filter.x.process", filter)
	git(t, c.Dir, "config", "merge.x.driver", filter+" %O %A %B")
	writeFile(t, filepath.Join(c.Dir, ".git", "info", "attributes"), "* filter=x merge=x\n")
	commit(t, c.Dir, "w.txt", "w\n")
	want := git(t, c.Dir, "rev-parse", "HEAD")

	// What the worker's setup does when git runs there, so that the markers
	// prove something.
	git(t, c.Dir, "status")
	writeFile(t, filepath.Join(c.Dir, "w.txt"), "changed\n")
	git(t, c.Dir, "checkout", "--quiet", "--", "w.txt")
	git(t, c.Dir, "checkout", "--quiet", "-b", "side", "HEAD~1")
	git(t, c.Dir, "merge", "--quiet", "--ff-only", piece)
	for _, name := range []string{"fsmonitor", "filter", "post-merge", "post-checkout", "post-commit"} {
		if got := readFile(t, markers); !strings.Contains(got, name+"\n") {
			t.Fatalf("%s did not run in the clone, so this test proves nothing:\n%s", name, got)
		}
	}
	if err := os.Remove(markers); err != nil {
		t.Fatal(err)
	}

	// The task repository has moved on, so the merge is a real one.
	start := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "branch", "tip", start)
	commit(t, v.Dir, "t.txt", "t\n")
	got, err := v.FetchJob(t.Context(), c, piece)
	if got != want || err != nil {
		t.Fatalf("fetched %s, %v; want %s", got, err, want)
	}
	if conflict, err := v.Merge(t.Context(), got, "Merge piece"); conflict != nil || err != nil {
		t.Fatal(conflict, err)
	}
	if err := v.Advance(t.Context(), "tip", git(t, v.Dir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(markers); err == nil {
		t.Errorf("something of the worker ran:\n%s", got)
	}
	wantClean(t, v)
}

func TestLendCloneRefusals(t *testing.T) {
	f := newFixture(t)
	v, _, head := f.lent()
	dst := filepath.Join(f.root, "second")
	for name, call := range map[string]func() error{
		"exists": func() error {
			_, err := v.LendClone(t.Context(), filepath.Join(f.root, "worker"), "other", head)
			return err
		},
		"bad branch": func() error { _, err := v.LendClone(t.Context(), dst, "-x", head); return err },
		"bad commit": func() error { _, err := v.LendClone(t.Context(), dst, "other", "HEAD"); return err },
		"no commit": func() error {
			_, err := v.LendClone(t.Context(), dst, "other", strings.Repeat("a", len(head)))
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: no error", name)
		}
		for _, path := range []string{dst, dst + partialSuffix} {
			if _, err := os.Lstat(path); err == nil {
				t.Errorf("%s: %s is left", name, path)
			}
		}
	}
}

func TestLendCloneReplacesPartialClone(t *testing.T) {
	f := newFixture(t)
	v, _ := f.started(f.clone())
	head := git(t, v.Dir, "rev-parse", "HEAD")
	dst := filepath.Join(f.root, "worker")
	writeFile(t, filepath.Join(dst+partialSuffix, "junk"), "x")
	if _, err := v.LendClone(t.Context(), dst, piece, head); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "junk")); err == nil {
		t.Error("junk of an earlier attempt")
	}
}

func TestLendCloneOfTheTaskBranchItself(t *testing.T) {
	f := newFixture(t)
	v, _ := f.started(f.clone())
	head := git(t, v.Dir, "rev-parse", "HEAD")
	// The branch of the worker may have the name that the task repository's
	// HEAD has, which the clone starts on.
	c, err := v.LendClone(t.Context(), filepath.Join(f.root, "worker"), job, head)
	if err != nil {
		t.Fatal(err)
	}
	if branch, err := c.Branch(); branch != job || err != nil {
		t.Errorf("branch %q, %v", branch, err)
	}
}

func TestAdvance(t *testing.T) {
	f := newFixture(t)
	v, _ := f.started(f.clone())
	start := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "branch", "tip", start)
	tip := func() string { return git(t, v.Dir, "rev-parse", "refs/heads/tip") }

	commit(t, v.Dir, "a.txt", "a\n")
	next := git(t, v.Dir, "rev-parse", "HEAD")
	if err := v.Advance(t.Context(), "tip", next); err != nil || tip() != next {
		t.Fatalf("tip %s, %v; want %s", tip(), err, next)
	}
	// Where it is already.
	if err := v.Advance(t.Context(), "tip", next); err != nil || tip() != next {
		t.Errorf("tip %s, %v", tip(), err)
	}
	wantClean(t, v)
}

func TestAdvanceTheCurrentBranchMovesTheFiles(t *testing.T) {
	f := newFixture(t)
	v, _ := f.started(f.clone())
	start := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "checkout", "--quiet", "-b", "side")
	commit(t, v.Dir, "a.txt", "a\n")
	next := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "checkout", "--quiet", job)
	if got := git(t, v.Dir, "rev-parse", "HEAD"); got != start {
		t.Fatal("setup")
	}
	if err := v.Advance(t.Context(), job, next); err != nil {
		t.Fatal(err)
	}
	if got := git(t, v.Dir, "rev-parse", "HEAD"); got != next {
		t.Errorf("HEAD %s, want %s", got, next)
	}
	if got := readFile(t, filepath.Join(v.Dir, "a.txt")); got != "a\n" {
		t.Errorf("a.txt %q", got)
	}
	wantClean(t, v)
}

func TestAdvanceRefusesNonDescendant(t *testing.T) {
	f := newFixture(t)
	v, _ := f.started(f.clone())
	start := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "branch", "tip", start)
	commit(t, v.Dir, "a.txt", "a\n")
	ahead := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "checkout", "--quiet", "-b", "diverged", start)
	commit(t, v.Dir, "b.txt", "b\n")
	diverged := git(t, v.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "checkout", "--quiet", job)
	git(t, v.Dir, "branch", "-f", "tip", ahead)

	for name, commit := range map[string]string{
		"diverged": diverged,
		"behind":   start,
		"unknown":  strings.Repeat("a", len(start)),
		"not full": "HEAD",
	} {
		if err := v.Advance(t.Context(), "tip", commit); err == nil {
			t.Errorf("%s: no error", name)
		}
		if got := git(t, v.Dir, "rev-parse", "refs/heads/tip"); got != ahead {
			t.Errorf("%s: tip moved to %s", name, got)
		}
	}
	if err := v.Advance(t.Context(), "missing", ahead); err == nil {
		t.Error("a branch that does not exist was made")
	}
	if err := v.Advance(t.Context(), "-x", ahead); err == nil {
		t.Error("a bad name")
	}
	if got := git(t, v.Dir, "branch", "--list", "missing"); got != "" {
		t.Errorf("branch %q", got)
	}
}

func TestMergeWork(t *testing.T) {
	f := newFixture(t)
	v, c, head := f.lent()
	commit(t, c.Dir, "w.txt", "w\n")
	work, err := v.FetchJob(t.Context(), c, piece)
	if err != nil {
		t.Fatal(err)
	}
	commit(t, v.Dir, "t.txt", "t\n")
	if got, err := v.ChangedSince(t.Context(), work); len(got) != 1 || got[0] != "t.txt" || err != nil {
		t.Errorf("changed since the work: %q, %v", got, err)
	}
	if conflict, err := v.MergeWork(t.Context(), work, "Merge piece"); conflict != nil || err != nil {
		t.Fatal(conflict, err)
	}
	merged := git(t, v.Dir, "rev-parse", "HEAD")
	if got := git(t, v.Dir, "log", "-1", "--format=%s"); got != "Merge piece" {
		t.Errorf("message %q", got)
	}
	if got, err := v.ChangedSince(t.Context(), merged); got != nil || err != nil {
		t.Errorf("changed since HEAD: %q, %v", got, err)
	}

	// What is in the way is the worker's doing.
	if err := v.Undo(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	if got := git(t, v.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %s after Undo, want %s", got, head)
	}
	if branch := git(t, v.Dir, "branch", "--show-current"); branch != job {
		t.Errorf("branch %s", branch)
	}
	wantClean(t, v)
	writeFile(t, filepath.Join(v.Dir, "w.txt"), "in the way\n")
	if conflict, err := v.MergeWork(t.Context(), work, "Merge piece"); conflict != nil || !errors.Is(err, ErrClone) {
		t.Errorf("conflict %v, err %v", conflict, err)
	}
	if err := v.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}

	// A conflict.
	commit(t, v.Dir, "w.txt", "other\n")
	conflict, err := v.MergeWork(t.Context(), work, "Merge piece")
	if err != nil || conflict == nil || len(conflict.Paths) != 1 || conflict.Paths[0] != "w.txt" {
		t.Fatalf("conflict %+v, err %v", conflict, err)
	}
	before := git(t, v.Dir, "rev-parse", "HEAD")
	if err := v.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(v.Dir, ".git", "MERGE_HEAD")); err == nil || git(t, v.Dir, "rev-parse", "HEAD") != before {
		t.Error("Renew did not end the merge")
	}
	wantClean(t, v)
	if err := v.Undo(t.Context(), "HEAD"); err == nil {
		t.Error("Undo took a name")
	}
}
