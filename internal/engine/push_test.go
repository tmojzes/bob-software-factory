package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// mergedJob is a job that is about to be published, with a commit that the
// builder does not have: a merge of the base branch.
func (f *fixture) mergedJob() job.Job {
	f.t.Helper()
	f.forge()
	f.bobs(works, nil)
	h := f.building(specText("T"))
	defer h.Release()
	f.steps(h, job.Checking)
	f.upstream("theirs.txt", "x")
	j := f.steps(h, job.Reviewing, job.Publishing)
	if f.clone("rev-parse", "HEAD") == j.CheckedHead {
		f.t.Fatal("the clone has the merge, so this test proves nothing")
	}
	return j
}

// arrive pushes the job's commit, as a factory that is killed before it saves
// that.
func (f *fixture) arrive(j job.Job) {
	f.t.Helper()
	if err := f.engine.Owner.Push(f.t.Context(), f.path(j.ID, "verify"), j.CheckedHead, j.Branch, ""); err != nil {
		f.t.Fatal(err)
	}
	f.change(j.ID, func(saved *job.Job) { saved.PushingHead = j.CheckedHead })
}

// prePush is the owner's hook for pushes. It may kill the factory.
func (f *fixture) prePush(script string) {
	f.t.Helper()
	f.hook(filepath.Join(f.owner, ".git", "hooks", "pre-push"), script)
}

// refuseOnce is a hook that fails the first time.
func (f *fixture) refuseOnce() string {
	return "test -e '" + f.path(1, "refused") + "' || { touch '" + f.path(1, "refused") + "'; echo not today >&2; exit 1; }\n"
}

func (f *fixture) rework(next job.Stage) {
	f.t.Helper()
	f.change(1, func(j *job.Job) { j.Stage, j.Next = job.Rework, next })
}

// runOrRework is a run, and another after a rework if the job is stuck.
func (f *fixture) runOrRework(next job.Stage) {
	f.t.Helper()
	f.run()
	if f.job(1).Stage == job.Stuck {
		f.rework(next)
		f.run()
	}
}

// notForced fails the test unless all that was ever pushed is still there.
func (f *fixture) notForced() {
	f.t.Helper()
	for _, commit := range f.pushes() {
		git(f.t, f.origin, "merge-base", "--is-ancestor", commit, f.job(1).Branch)
	}
}

// fetchFails makes the owner's repo fail to contact origin, other than to push, from
// the nth time on.
func (f *fixture) fetchFails(n int) (repair func()) {
	f.t.Helper()
	script, count := filepath.Join(filepath.Dir(f.owner), "upload-pack"), f.path(1, "contacts")
	f.hook(script, "echo x >> '"+count+"'\ntest $(wc -l < '"+count+"') -lt "+strconv.Itoa(n)+" || { echo no route >&2; exit 1; }\nexec git-upload-pack \"$@\"\n")
	git(f.t, f.owner, "config", "remote.origin.uploadpack", "'"+script+"'")
	return func() { git(f.t, f.owner, "config", "--unset", "remote.origin.uploadpack") }
}

// A push arrives, its factory is killed, and a later attempt is refused.
func TestArrivedThenRefused(t *testing.T) {
	t.Run("same commit", func(t *testing.T) {
		f := newFixture(t)
		f.mergedJob()
		f.hook(filepath.Join(f.origin, "hooks", "post-receive"), "cat >> pushes; "+killFactory+"\n")
		f.crash("a script")
		f.prePush(f.refuseOnce())
		f.runOrRework(job.Building)
		f.published(1)
		f.notForced()
		if n := len(f.pushes()); n != 1 {
			t.Errorf("%d pushes", n)
		}
	})
	for _, next := range []job.Stage{job.Publishing, job.Building} {
		t.Run("later commit, rework from "+string(next), func(t *testing.T) {
			f := newFixture(t)
			a := f.mergedJob().CheckedHead
			f.arrive(f.job(1))
			f.prePush(f.refuseOnce())
			f.upstream("theirs.txt", "y")
			f.run()
			j := f.job(1)
			if j.Stage != job.Stuck || j.PushedHead != a || j.PushingHead != j.CheckedHead {
				t.Errorf("job = %+v", j)
			}
			f.rework(next)
			f.run()
			f.published(1)
			f.notForced()
		})
	}
}

// Git may fail although origin has the commit.
func TestPushThatFailsAfterItArrived(t *testing.T) {
	f := newFixture(t)
	j := f.mergedJob()
	script := filepath.Join(filepath.Dir(f.owner), "receive-pack")
	f.hook(script, "git-receive-pack \"$@\"\necho lost the connection >&2\nexit 1\n")
	git(t, f.owner, "config", "remote.origin.receivepack", "'"+script+"'")
	f.run()
	if f.job(1).Stage == job.Stuck {
		git(t, f.owner, "config", "--unset", "remote.origin.receivepack")
		f.upstream("theirs.txt", "y")
		f.rework(job.Publishing)
		f.run()
	}
	f.published(1)
	f.notForced()
	if got := f.job(1).CheckedHead; got != j.CheckedHead {
		t.Errorf("%s was published, not %s", got, j.CheckedHead)
	}
	contains(t, f.out.String(), "origin has the commit")
}

func TestCleanupFailureAfterPush(t *testing.T) {
	f := newFixture(t)
	f.mergedJob()
	trees := filepath.Join(f.owner, ".git", "worktrees")
	t.Cleanup(func() { os.Chmod(trees, 0o700) })
	f.prePush("chmod 500 '" + trees + "'\n")
	f.run()
	f.published(1)
	contains(t, f.out.String(), "origin has the commit", "worktree")
}

// A factory is killed after it has saved which commit it is going to push, and
// before the owner's repo has that commit. An earlier one is at origin.
func TestCrashBeforeTheNextPush(t *testing.T) {
	f := newFixture(t)
	a := f.mergedJob().CheckedHead
	f.arrive(f.job(1))
	// It runs when the commit is taken from the verify directory, and has the
	// environment of the factory.
	script := filepath.Join(filepath.Dir(f.owner), "pack-objects")
	f.hook(script, `if test -n "$`+envPID+`" && case "$PWD" in */verify/.git) true;; *) false;; esac && grep -q '"Stage": "publishing"' ../../job.json; then
	touch ../../killed; kill -9 $`+envPID+`; exit 1
fi
exec "$@"
`)
	git(t, f.owner, "config", "--global", "uploadpack.packObjectsHook", script)
	f.upstream("theirs.txt", "y")
	f.crash("a script")
	j := f.job(1)
	if !exists(f.path(1, "killed")) || j.Stage != job.Publishing || j.PushingHead != j.CheckedHead || j.CheckedHead == a {
		t.Fatalf("job = %+v", j)
	}
	if f.pushes()[len(f.pushes())-1] != a {
		t.Fatal("it was pushed, so this test proves nothing")
	}
	f.upstream("theirs.txt", "z")
	f.runOrRework(job.Building)
	f.published(1)
	f.notForced()
}

func TestDeletedBranchIsPushedAgain(t *testing.T) {
	f := newFixture(t)
	j := f.mergedJob()
	f.arrive(j)
	f.change(1, func(saved *job.Job) { saved.PushedHead, saved.PushingHead = j.CheckedHead, "" })
	git(t, f.origin, "update-ref", "-d", "refs/heads/"+j.Branch)
	if err := os.Remove(filepath.Join(f.origin, "pushes")); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.published(1)
	if n := len(f.pushes()); n != 1 {
		t.Errorf("%d pushes", n)
	}
}

// Without an answer nothing is done that depends on it.
func TestOriginCannotBeAsked(t *testing.T) {
	for name, c := range map[string]struct {
		stage job.Stage
		// contacts is how many work: the first fetches the base branch.
		contacts int
		prePush  string
	}{
		"in the check step":     {job.Checking, 1, ""},
		"before the push":       {job.Publishing, 1, ""},
		"after the push failed": {job.Publishing, 2, "exit 1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.mergedJob().CheckedHead
			if c.prePush == "" {
				f.arrive(f.job(1))
			} else {
				f.prePush(c.prePush)
			}
			h := f.acquire(1)
			f.set(h, func(j *job.Job) { j.Stage = c.stage })
			f.config()
			repair := f.fetchFails(c.contacts + 1)
			err := f.step(h)
			if err == nil || isOwnFault(err) || !strings.Contains(err.Error(), "no route") {
				t.Errorf("err = %v", err)
			}
			if j := f.job(1); j.Stage != c.stage || j.PushingHead != a || j.PushedHead != "" || exists(f.path(1, "stuck.md")) {
				t.Errorf("job = %+v", j)
			}
			if len(fakebin.GHCalls(t)) != 0 {
				t.Error("gh was called")
			}
			repair()
			os.Remove(filepath.Join(f.owner, ".git", "hooks", "pre-push"))
			h.Release()
			f.run()
			f.published(1)
			f.notForced()
		})
	}
}

// What was refused may be why the builder has to start anew.
func TestRefusedCommitIsNotBuiltOn(t *testing.T) {
	f := newFixture(t)
	a := f.mergedJob().CheckedHead
	f.prePush(f.refuseOnce())
	f.run()
	if j := f.job(1); j.Stage != job.Stuck || j.PushingHead != a || j.PushedHead != "" {
		t.Errorf("job = %+v", j)
	}
	f.bobs([]fakebin.Response{{Sh: "git reset --quiet --hard refs/factory/base && echo other > other.txt && git add . && git commit --quiet -m other"}}, nil)
	f.rework(job.Building)
	f.run()
	f.published(1)
	if log := git(t, f.origin, "log", "--format=%H %s", f.job(1).Branch); strings.Contains(log, a) || strings.Contains(log, " work") {
		t.Errorf("it was built on:\n%s", log)
	}
}

// Someone else's commit on the branch is never overwritten.
func TestForeignCommitIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	j := f.mergedJob()
	git(t, f.other, "push", "--quiet", "origin", "HEAD~1:refs/heads/"+j.Branch)
	sh(t, f.other, "git checkout --quiet -b theirs && git commit --quiet --allow-empty -m theirs && git push --quiet origin HEAD:refs/heads/"+j.Branch)
	foreign := git(t, f.origin, "rev-parse", j.Branch)
	for range 2 {
		f.run()
		if got := f.job(1); got.Stage != job.Stuck || got.Next != job.Publishing || got.PushedHead != "" || got.PushingHead != j.CheckedHead || git(t, f.origin, "rev-parse", j.Branch) != foreign {
			t.Errorf("job = %+v", got)
		}
		f.rework(job.Publishing)
	}
}

// Otherwise origin may be asked before the push arrives.
func TestOrphanedPushKilledBeforeRerun(t *testing.T) {
	f := newFixture(t)
	f.mergedJob()
	seen, orphan := f.path(1, "orphan.pid-seen"), f.path(1, "orphan")
	f.prePush(fmt.Sprintf(`if test -n "$%s"; then echo $$ > '%s'; kill -9 $%s; sleep 60; exit 1; fi
if kill -0 $(cat '%s') 2>/dev/null; then echo alive > '%s'; else echo dead > '%s'; fi
`, envPID, seen, envPID, seen, orphan, orphan))
	f.crash("a script")
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, seen)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Its group, unless that has ended.
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid != syscall.Getpgrp() {
			syscall.Kill(-pgid, syscall.SIGKILL)
			time.Sleep(100 * time.Millisecond)
		}
	})
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatal("the push has ended with its factory, so this test proves nothing")
	}
	f.run()
	f.published(1)
	if got := readFile(t, orphan); got != "dead\n" {
		t.Errorf("when the push was repeated, the interrupted one was %s", got)
	}
	if exists(f.path(1, "push.pid")) {
		t.Error("there is a PID file")
	}
}

// A push arrives after the check step has asked for it, so the next commit is
// not built on it.
func TestLateArrivalIsBuiltOn(t *testing.T) {
	late := func(t *testing.T) (f *fixture, a string) {
		f = newFixture(t)
		j := f.mergedJob()
		a = j.CheckedHead
		git(t, f.owner, "fetch", "--quiet", f.path(1, "verify"), a+":refs/factory/jobs/"+j.Branch)
		f.change(1, func(j *job.Job) { j.PushingHead = a })
		f.upstream("theirs.txt", "y")
		return f, a
	}
	arrives := func(f *fixture, a string) {
		git(f.t, f.owner, "push", "--quiet", "origin", a+":refs/heads/"+f.job(1).Branch)
	}
	t.Run("before the push", func(t *testing.T) {
		f, a := late(t)
		f.during("reviewer", func() {
			if j := f.job(1); j.PushingHead != a || j.PushedHead != "" || j.CheckedHead == a {
				t.Errorf("job = %+v", j)
			}
			arrives(f, a)
		})
		f.run()
		f.published(1)
		f.notForced()
		// For the base branch, and then for what has arrived.
		if n := strings.Count(f.out.String(), "back to the checks"); n != 2 || f.job(1).CheckedHead == a {
			t.Errorf("back %d times\n%s", n, f.out)
		}
		if n := len(callsTo(t, "builder")); n != 1 {
			t.Errorf("%d builds", n)
		}
	})
	// As it is left when the next push was refused because of it.
	t.Run("rework from publishing", func(t *testing.T) {
		f, a := late(t)
		f.during("reviewer", func() { arrives(f, a) })
		h := f.acquire(1)
		f.steps(h, job.Checking, job.Reviewing, job.Publishing)
		f.set(h, func(j *job.Job) {
			j.Stage, j.Next = job.Stuck, job.Publishing
			j.PushedHead, j.PushingHead = a, j.CheckedHead
		})
		h.Release()
		if j := f.mustRework(1, ""); j.Stage != job.Rework || j.Next != job.Publishing {
			t.Errorf("job = %+v", j)
		}
		f.run()
		f.published(1)
		f.notForced()
	})
}
