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
