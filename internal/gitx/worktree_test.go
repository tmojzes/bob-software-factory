package gitx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

func TestFind(t *testing.T) {
	f := newFixture(t)
	top, err := filepath.EvalSymlinks(f.owner.Dir)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(top, "a", "b")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(filepath.Dir(top), "linked")
	git(t, top, "worktree", "add", "--quiet", "--detach", linked)
	for dir, want := range map[string]string{top: top, sub: top, linked: linked} {
		got, err := Find(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if got.Dir != want {
			t.Errorf("Find(%s) = %s, want %s", dir, got.Dir, want)
		}
	}
	id, err := Owner{Dir: top}.RepoID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := (Owner{Dir: linked}).RepoID(t.Context()); err != nil || got != id {
		t.Errorf("the linked worktree is of repo %s (%v), want %s", got, err, id)
	}
}

func TestFindOutsideARepo(t *testing.T) {
	f := newFixture(t)
	for _, dir := range []string{t.TempDir(), f.origin, filepath.Join(f.owner.Dir, ".git")} {
		_, err := Find(t.Context(), dir)
		if err == nil || !strings.Contains(err.Error(), "not in the working tree of a git repository") || strings.Contains(err.Error(), "\n") {
			t.Errorf("Find(%s): %v", dir, err)
		}
	}
}

func TestFindWithoutGit(t *testing.T) {
	hermetic(t)
	t.Setenv("PATH", t.TempDir())
	_, err := Find(t.Context(), t.TempDir())
	if err == nil || errors.Is(err, proc.ErrTimeout) || strings.Contains(err.Error(), "working tree") {
		t.Errorf("err = %v", err)
	}
}

func TestLikelyBase(t *testing.T) {
	f := newFixture(t)
	likely := func(want string) {
		t.Helper()
		got, err := f.owner.LikelyBase(t.Context())
		if err != nil || got != want {
			t.Errorf("LikelyBase = %q, %v, want %q", got, err, want)
		}
	}
	// No network is used.
	git(t, f.owner.Dir, "config", "remote.origin.url", "https://git.invalid/team/repo.git")
	git(t, f.owner.Dir, "checkout", "--quiet", "-b", "feature")
	git(t, f.owner.Dir, "update-ref", "refs/remotes/origin/trunk/next", "HEAD")
	git(t, f.owner.Dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk/next")
	likely("trunk/next")
	git(t, f.owner.Dir, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	likely("feature")
	git(t, f.owner.Dir, "checkout", "--quiet", "--orphan", "unborn")
	likely("unborn")
	git(t, f.owner.Dir, "checkout", "--quiet", "--force", "--detach", "feature")
	if got, err := f.owner.LikelyBase(t.Context()); err == nil {
		t.Errorf("LikelyBase = %q with a detached HEAD", got)
	}
}

func TestStatusChangesNothing(t *testing.T) {
	f := newFixture(t)
	if got, err := f.owner.Status(t.Context()); err != nil || got != "" {
		t.Fatalf("Status = %q, %v", got, err)
	}
	// Git would save in the index that the file is as it was.
	path := filepath.Join(f.owner.Dir, "Taskfile.yml")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(f.owner.Dir, ".git", "index")
	before := readFile(t, index)
	if got, err := f.owner.Status(t.Context()); err != nil || got != "" {
		t.Errorf("Status = %q, %v", got, err)
	}
	if readFile(t, index) != before {
		t.Error("the owner's index has changed")
	}
	writeFile(t, path, "changed\n")
	writeFile(t, filepath.Join(f.owner.Dir, "new"), "")
	if got, err := f.owner.Status(t.Context()); err != nil || got != " M Taskfile.yml\n?? new" {
		t.Errorf("Status = %q, %v", got, err)
	}
}

// Snapshot writes the commit at HEAD of the worktree it is run in, without a
// .git among the files, and with none of the owner's hooks or template.
func TestSnapshot(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(f.root, "hook-ran")
	hooks, template := filepath.Join(f.root, "hooks"), filepath.Join(f.root, "owners-template")
	writeScript(t, filepath.Join(hooks, "post-checkout"), "touch "+marker+"\n")
	writeScript(t, filepath.Join(template, "hooks", "post-checkout"), "touch "+marker+"\n")
	linked := filepath.Join(f.root, "linked")
	git(t, f.owner.Dir, "worktree", "add", "--quiet", "-b", "other", linked)
	commit(t, linked, "only-here.txt", "committed\n")
	writeFile(t, filepath.Join(linked, "only-here.txt"), "changed\n")
	writeFile(t, filepath.Join(linked, "untracked.txt"), "untracked\n")
	git(t, f.root, "config", "--global", "core.hooksPath", hooks)
	git(t, f.root, "config", "--global", "init.templateDir", template)
	before := git(t, f.owner.Dir, "for-each-ref") + git(t, f.owner.Dir, "worktree", "list") + git(t, linked, "status", "--porcelain")

	files, err := Owner{Dir: linked}.Snapshot(t.Context(), filepath.Join(f.root, "snap"))
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(files, "only-here.txt")); got != "committed\n" {
		t.Errorf("only-here.txt = %q", got)
	}
	for _, name := range []string{".git", "untracked.txt"} {
		if _, err := os.Lstat(filepath.Join(files, name)); err == nil {
			t.Errorf("the files have %s", name)
		}
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Error("a hook ran")
	}
	if after := git(t, f.owner.Dir, "for-each-ref") + git(t, f.owner.Dir, "worktree", "list") + git(t, linked, "status", "--porcelain"); after != before {
		t.Errorf("the owner's repo changed:\n%s\nwas\n%s", after, before)
	}

	git(t, linked, "checkout", "--quiet", "--orphan", "unborn")
	if _, err := (Owner{Dir: linked}).Snapshot(t.Context(), filepath.Join(f.root, "snap2")); err == nil || !strings.Contains(err.Error(), "no commit") {
		t.Errorf("err = %v", err)
	}
}

// The snapshot needs nothing from the user's git settings, so one that fails
// for any repo, such as a filter that is required and cannot run, does not
// fail it.
func TestSnapshotIgnoresGlobalGitSettings(t *testing.T) {
	f := newFixture(t)
	commit(t, f.owner.Dir, ".gitattributes", "* filter=x\n")
	commit(t, f.owner.Dir, "data.txt", "committed\n")
	global := os.Getenv("GIT_CONFIG_GLOBAL")
	writeFile(t, global, readFile(t, global)+"[filter \"x\"]\n\tsmudge = false\n\trequired = true\n")
	files, err := f.owner.Snapshot(t.Context(), filepath.Join(f.root, "snap"))
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(files, "data.txt")); got != "committed\n" {
		t.Errorf("data.txt = %q", got)
	}
}

func TestIsRemoteBranch(t *testing.T) {
	f := newFixture(t)
	git(t, f.owner.Dir, "update-ref", "refs/remotes/origin/team/next", "HEAD")
	for name, want := range map[string]bool{"main": true, "team/next": true, "develop": false, "a..b": false, "-x": false, "HEAD": false} {
		if got, err := f.owner.IsRemoteBranch(t.Context(), name); err != nil || got != want {
			t.Errorf("IsRemoteBranch(%q) = %v, %v, want %v", name, got, err, want)
		}
	}
}
