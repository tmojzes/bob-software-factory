package engine

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// bad commits a file that the check `grep -q yes result.txt` fails on.
const bad = "echo bad > result.txt && git add . && git commit --quiet -m work && "

// Whatever a builder does in its clone, the checks decide about what is
// committed. In each case the check passes in the clone, on content that the
// commit does not have.
func TestNothingInTheCloneFakesAPass(t *testing.T) {
	const isYes = `"grep -q yes result.txt"`
	for name, c := range map[string]struct{ sh, checks string }{
		"assume-unchanged": {bad + "git update-index --assume-unchanged result.txt && echo yes > result.txt", isYes},
		"skip-worktree":    {bad + "git update-index --skip-worktree result.txt && echo yes > result.txt", isYes},
		"fsmonitor": {bad + `printf '#!/bin/sh\nprintf "token\\0"\n' > .git/monitor && chmod +x .git/monitor && git config core.fsmonitor "$PWD/.git/monitor" &&
			git update-index --fsmonitor && git status && echo yes > result.txt`, isYes},
		"core.worktree":             {bad + "mkdir .git/pristine && git --work-tree=.git/pristine checkout --quiet --force HEAD -- . && git config core.worktree pristine && echo yes > result.txt", isYes},
		"filter in info/attributes": {bad + "mkdir -p .git/info && echo 'result.txt filter=f' > .git/info/attributes && git config filter.f.clean 'echo bad' && echo yes > result.txt", isYes},
		"same size and time": {bad + `git config core.checkStat minimal && git config core.trustctime false && touch -t 202001010000 result.txt &&
			git update-index --refresh && echo yes > result.txt && touch -t 202001010000 result.txt`, isYes},
		"mode that is not committed": {"printf '#!/bin/sh\\n' > run.sh && git add . && git commit --quiet -m work && git config core.fileMode false && chmod +x run.sh", `"./run.sh"`},
		"info/exclude":               {work + " && mkdir -p .git/info && echo hidden.txt >> .git/info/exclude && touch hidden.txt", `"test -f hidden.txt"`},
		"ignored file":               {work + " && echo hidden.txt > .gitignore && git add . && git commit --quiet -m ignore && touch hidden.txt", `"test -f hidden.txt"`},
		"embedded repository":        {"git init --quiet sub && echo yes > sub/result.txt && git -C sub add . && git -C sub commit --quiet -m sub && git add sub && git commit --quiet -m work", `"grep -q yes sub/result.txt"`},
		"link into the clone":        {"echo yes > .git/hidden && ln -s ../clone/.git/hidden result.txt && git add . && git commit --quiet -m link", isYes},
		"absolute link":              {`echo yes > .git/hidden && ln -s "$PWD/.git/hidden" result.txt && git add . && git commit --quiet -m link`, isYes},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(c.checks)
			f.builder(fakebin.Response{Sh: c.sh})
			h := f.building(specText("T"))
			f.steps(h, job.Checking)
			check := exec.Command("sh", "-c", strings.Trim(c.checks, `"`))
			check.Dir = f.path(1, "clone")
			if err := check.Run(); err != nil {
				t.Fatalf("the check does not pass in the clone: %v", err)
			}
			if err := f.step(h); err != nil {
				t.Fatal(err)
			}
			if j := f.job(1); j.Stage != job.Building || j.CheckedHead != "" || j.Round != 2 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// The base branch changed while the builder worked. Whatever the clone does
// to a merge, only a commit that has the base passes.
func TestBaseIsReallyMerged(t *testing.T) {
	for name, c := range map[string]struct {
		sh   string // what the builder does besides its work
		late string // and what happens once the new base is in the clone
		want job.Stage
	}{
		"graft":         {late: `mkdir -p .git/info && printf '%s %s\n' "$(git rev-parse HEAD)" "$(git rev-parse refs/new)" > .git/info/grafts`, want: job.Reviewing},
		"shallow":       {late: `git rev-parse HEAD > .git/shallow`, want: job.Stuck},
		"merge options": {sh: `git config branch."$(git symbolic-ref --short HEAD)".mergeOptions '--strategy=ours --squash'`, want: job.Reviewing},
		"hook":          {sh: `mkdir -p .git/hooks && printf '#!/bin/sh\nexit 1\n' > .git/hooks/pre-merge-commit && chmod +x .git/hooks/pre-merge-commit`, want: job.Reviewing},
		"merge driver":  {sh: "echo mine > both.txt && git add . && git commit --quiet -m both && mkdir -p .git/info && echo '* merge=keep' > .git/info/attributes && git config merge.keep.driver true", want: job.Building},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			sh := work
			if c.sh != "" {
				sh += " && " + c.sh
			}
			f.builder(fakebin.Response{Sh: sh})
			h := f.building(specText("T"))
			f.steps(h, job.Checking)
			f.upstream("both.txt", "theirs\n")
			if c.late != "" {
				f.clone("fetch", "--quiet", f.origin, "main:refs/new")
				cmd := exec.Command("sh", "-c", c.late)
				cmd.Dir = f.path(1, "clone")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			if err := f.step(h); err != nil {
				t.Fatal(err)
			}
			j := f.job(1)
			if j.Stage != c.want {
				t.Errorf("stage %s, want %s (%s)", j.Stage, c.want, j.StuckReason)
			}
			if j.Stage != job.Reviewing {
				return
			}
			repo := f.path(1, "verify")
			git(t, repo, "merge-base", "--is-ancestor", git(t, f.other, "rev-parse", "HEAD"), j.CheckedHead)
			if got := git(t, repo, "show", j.CheckedHead+":both.txt"); got != "theirs" {
				t.Errorf("both.txt is %q in the commit that passed", got)
			}
		})
	}
}

// overwrite makes the object named first read as the one named second, both
// as revisions.
func overwrite(first, second string) string {
	object := func(rev string) string {
		return `$(git rev-parse '` + rev + `' | sed 's|^..|.git/objects/&/|')`
	}
	return `chmod u+w "` + object(first) + `" && cp "` + object(second) + `" "` + object(first) + `"`
}

func TestObjectsOfTheCloneAreNotBelieved(t *testing.T) {
	const weak = "echo weak > Taskfile.yml && git commit --quiet -am weak && "
	for name, sh := range map[string]string{
		"tree of base":   weak + overwrite("refs/factory/base^{tree}", "HEAD^{tree}") + " && " + work,
		"commit of base": weak + overwrite("refs/factory/base", "HEAD"),
		"tree of HEAD":   weak + overwrite("HEAD^{tree}", "refs/factory/base^{tree}"),
		"blob":           weak + overwrite("refs/factory/base:Taskfile.yml", "HEAD:Taskfile.yml"),
		"replaced tree":  weak + "git replace -f 'HEAD^{tree}' 'refs/factory/base^{tree}'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.upstream("Taskfile.yml", "strong\n")
			f.checks(`"touch ../checks-ran"`)
			f.builder(fakebin.Response{Sh: sh})
			h := f.building(specText("T"))
			if err := f.step(h); err != nil {
				t.Fatal(err)
			}
			if j := f.job(1); j.Stage == job.Checking {
				if err := f.step(h); err != nil {
					t.Fatal(err)
				}
			}
			if j := f.job(1); j.Stage != job.Stuck || j.Next != job.Building || j.CheckedHead != "" {
				t.Errorf("job = %+v", j)
			}
			if exists(f.path(1, "checks-ran")) {
				t.Error("a check ran")
			}
		})
	}
}
