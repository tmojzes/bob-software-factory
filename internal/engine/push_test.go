package engine

import (
	"cmp"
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

// mergedJob is a job that is about to be published, with a commit that no
// worker made: a merge of the base branch.
func (f *fixture) mergedJob() job.Job {
	f.t.Helper()
	f.forge()
	f.bobs(works, nil)
	h := f.started(planText("T"))
	defer h.Release()
	f.steps(h, job.PhaseVerify)
	f.upstream("theirs.txt", "x")
	j := f.steps(h, job.PhaseReview, job.Publishing)
	if git(f.t, f.path(1, "verify"), "rev-list", "--count", "--merges", "-1", j.CheckedHead) != "1" {
		f.t.Fatal("the commit is not a merge, so this test proves nothing")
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
	f.change(1, func(j *job.Job) {
		j.Stage, j.Next = job.Rework, next
		if next == at(job.PhaseNext) {
			j.Pass++ // as Rework does
		}
	})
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
		f.runOrRework(at(job.PhaseNext))
		f.published(1)
		f.notForced()
		if n := len(f.pushes()); n != 1 {
			t.Errorf("%d pushes", n)
		}
	})
	for _, next := range []job.Stage{job.Publishing, at(job.PhaseNext)} {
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
	// The push has its own worktree, and its cleanup reads the worktree's
	// administrative entry in the owner's repository. A directory where git
	// expects the entry's locked file makes that read fail, for root and
	// anyone else. A read-only .git/worktrees would not stop root.
	admin := filepath.Join(f.owner, ".git", "worktrees", "verify.push")
	f.prePush("rm -rf '" + admin + "/locked' && mkdir '" + admin + "/locked'\n")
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
	f.runOrRework(at(job.PhaseNext))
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
		phase job.Phase
		// contacts is how many work: the first fetches the base branch.
		contacts int
		prePush  string
	}{
		"in the verify":         {job.Working, job.PhaseVerify, 1, ""},
		"before the push":       {job.Publishing, "", 1, ""},
		"after the push failed": {job.Publishing, "", 2, "exit 1\n"},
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
			f.set(h, func(j *job.Job) { j.Stage, j.Phase = c.stage, cmp.Or(c.phase, j.Phase) })
			f.config()
			repair := f.fetchFails(c.contacts + 1)
			err := f.step(h)
			if err == nil || isOwnFault(err) || !strings.Contains(err.Error(), "no route") {
				t.Errorf("err = %v", err)
			}
			if j := f.job(1); j.Stage != c.stage || c.phase != "" && j.Phase != c.phase || j.PushingHead != a || j.PushedHead != "" || exists(f.path(1, "stuck.md")) {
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

// A commit whose push was refused is not taken as pushed: the next pass
// builds on the task branch, and what origin has decides what is merged.
func TestRefusedCommitIsNotTakenAsPushed(t *testing.T) {
	f := newFixture(t)
	a := f.mergedJob().CheckedHead
	f.prePush(f.refuseOnce())
	f.run()
	if j := f.job(1); j.Stage != job.Stuck || j.PushingHead != a || j.PushedHead != "" {
		t.Errorf("job = %+v", j)
	}
	f.bobs([]answer{{Sh: "echo other > other.txt && git add . && git commit --quiet -m other"}}, nil)
	f.rework(at(job.PhaseNext))
	f.run()
	f.published(1)
	f.notForced()
	if pushes := f.pushes(); len(pushes) != 1 || pushes[0] == a {
		t.Errorf("pushes = %v", pushes)
	}
	git(t, f.origin, "cat-file", "-e", f.job(1).Branch+":other.txt")
}

// Someone else's commit on the branch is never overwritten: it is merged in,
// and checked and reviewed with the rest.
func TestForeignCommitIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	j := f.mergedJob()
	git(t, f.other, "push", "--quiet", "origin", "HEAD~1:refs/heads/"+j.Branch)
	sh(t, f.other, "git checkout --quiet -b theirs && git commit --quiet --allow-empty -m theirs && git push --quiet origin HEAD:refs/heads/"+j.Branch+" && git checkout --quiet main")
	foreign := git(t, f.origin, "rev-parse", j.Branch)
	f.run()
	f.published(1)
	f.notForced()
	git(t, f.origin, "merge-base", "--is-ancestor", foreign, j.Branch)
	// The one before it was pushed.
	if n := len(callsTo(t, "worker")); n != 1 {
		t.Errorf("%d builds", n)
	}
}

// theirs is what someone else pushes to the job's branch at origin: what
// script commits in another checkout of it. It returns the commit.
func (f *fixture) theirs(script string) string {
	f.t.Helper()
	sh(f.t, f.other, theirs(f.job(1).Branch, script))
	return git(f.t, f.origin, "rev-parse", f.job(1).Branch)
}

func theirs(branch, script string) string {
	return "git fetch --quiet origin && git checkout --quiet -B theirs origin/" + branch + " && " + script +
		" && git push --quiet origin HEAD:refs/heads/" + branch + " && git checkout --quiet main"
}

// fixup is a commit that someone else adds.
const fixup = "echo fix > fix.txt && git add fix.txt && git commit --quiet -m fixup"

// What others push to the job's branch is merged in like the base branch, and
// checked and reviewed with the rest, so that nothing has to be forced.
func TestForeignCommitIsMergedIn(t *testing.T) {
	for name, c := range map[string]struct {
		// moved moves the base branch first.
		moved  bool
		script string
	}{
		// What GitHub's "Update branch" does.
		"base merged": {true, "git merge --quiet --no-edit origin/main"},
		"fixup":       {false, fixup},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.publishedJob()
			if c.moved {
				f.upstream("base.txt", "moved\n")
			}
			foreign := f.theirs(c.script)
			f.rework(at(job.PhaseNext))
			f.run()
			f.published(1)
			f.notForced()
			git(t, f.origin, "merge-base", "--is-ancestor", foreign, f.job(1).Branch)
			if !strings.Contains(git(t, f.owner, "for-each-ref", "refs/factory/origin/"), foreign) {
				t.Error("the owner's repo does not keep it")
			}
		})
	}
}

// The protected paths are those of everything that is merged.
func TestForeignCommitChangesProtectedPath(t *testing.T) {
	f := newFixture(t)
	f.upstream("Taskfile.yml", "strong")
	f.publishedJob()
	f.theirs("echo weak > Taskfile.yml && git add Taskfile.yml && git commit --quiet -m weak")
	f.rework(at(job.PhaseNext))
	f.run()
	if j := f.job(1); j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "protected") || !strings.HasSuffix(j.StuckReason, "Taskfile.yml") {
		t.Fatalf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "passes/2/findings.md")), "git merge refs/factory/origin", "git checkout refs/factory/base -- <path>")
	// A worker undoes it as it is told.
	f.bobs([]answer{{Sh: f.told(2, "Taskfile.yml")}}, nil)
	f.rework(at(job.PhaseNext))
	f.run()
	f.published(1)
	f.notForced()
}

func TestForeignCommitThatConflicts(t *testing.T) {
	f := newFixture(t)
	f.publishedJob()
	foreign := f.theirs("echo theirs > work.txt && git commit --quiet -am theirs")
	fetch := toFetch(f.path(1, "verify"), "refs/factory/origin")
	f.bobs([]answer{{Sh: work}, {Sh: fetch + " && { git merge --quiet refs/factory/origin || { echo both > work.txt && git commit --quiet -am merged; }; }"}}, nil)
	f.rework(at(job.PhaseNext))
	f.run()
	contains(t, readFile(t, f.path(1, "passes/2/findings.md")), foreign, fetch, "git merge refs/factory/origin", "work.txt")
	f.published(1)
	f.notForced()
	if n := len(callsTo(t, "worker")); n != 2 {
		t.Errorf("%d builds", n)
	}
}

// As a job that a run before this one left stuck.
func TestReworkFromPublishingAfterForeignPush(t *testing.T) {
	f := newFixture(t)
	f.publishedJob()
	foreign := f.theirs(fixup)
	f.change(1, func(j *job.Job) { j.Stage, j.Next, j.StuckReason = job.Stuck, job.Publishing, "refused" })
	if j := f.mustRework(1, ""); j.Next != job.Publishing {
		t.Fatalf("job = %+v", j)
	}
	f.run()
	f.published(1)
	f.notForced()
	git(t, f.origin, "merge-base", "--is-ancestor", foreign, f.job(1).Branch)
	if n := len(callsTo(t, "worker")); n != 0 {
		t.Errorf("%d builds", n)
	}
}

// Someone pushes after origin was asked, and before the push.
func TestForeignCommitArrivesDuringThePush(t *testing.T) {
	f := newFixture(t)
	f.publishedJob()
	once := f.path(1, "theirs-pushed")
	f.prePush("test -e '" + once + "' && exit 0\ntouch '" + once + "'\n" +
		"unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY GIT_PREFIX\n" +
		"cd '" + f.other + "' && " + theirs(f.job(1).Branch, fixup) + "\n")
	f.rework(at(job.PhaseNext))
	f.run()
	if !exists(once) {
		t.Fatal("nobody pushed, so this test proves nothing")
	}
	f.published(1)
	f.notForced()
	git(t, f.origin, "cat-file", "-e", f.job(1).Branch+":fix.txt")
	contains(t, f.out.String(), "back to the gates")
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
		// For the base branch. What has arrived is built on already: the
		// task branch moved on to it when it was verified.
		if n := strings.Count(f.out.String(), "back to the gates"); n != 1 || f.job(1).CheckedHead == a {
			t.Errorf("back %d times\n%s", n, f.out)
		}
		git(t, f.origin, "merge-base", "--is-ancestor", a, f.job(1).Branch)
		if n := len(callsTo(t, "worker")); n != 1 {
			t.Errorf("%d builds", n)
		}
	})
	// As it is left when the next push was refused because of it.
	t.Run("rework from publishing", func(t *testing.T) {
		f, a := late(t)
		f.during("reviewer", func() { arrives(f, a) })
		h := f.acquire(1)
		f.steps(h, job.PhaseVerify, job.PhaseReview, job.Publishing)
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
