package engine

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// bad commits a file that the check `grep -q yes result.txt` fails on.
const bad = "echo bad > result.txt && git add . && git commit --quiet -m work && "

// sameName skips the test on a file system that keeps the names apart.
func sameName(t *testing.T, a, b string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, a), "")
	if !exists(filepath.Join(dir, b)) {
		t.Skip("this file system keeps the spellings apart")
	}
}

// Whatever a worker does in its clone, the checks decide about what is
// committed. In each case the check passes in the clone, on content that the
// commit does not have.
func TestNothingInTheCloneFakesAPass(t *testing.T) {
	const isYes = `"grep -q yes result.txt"`
	// Only a file system that takes another spelling of a name for the same
	// lets these links lead anywhere.
	alias := func(name, spelled string) string {
		return "echo yes > .git/hidden && ln -s . " + name + " && ln -s " + spelled + "/../1/.git/hidden result.txt && git add . && git commit --quiet -m link"
	}
	for name, c := range map[string]struct{ sh, checks string }{
		"link through another case": {alias("s", "\u017f"), isYes},
		"link through another form": {alias("\u00e9", "e\u0301"), isYes},
		"link through a later name": {alias("s", "build/../\u017f"), `"mkdir -p build && grep -q yes result.txt"`},
		"link through a long path": {`p=$(printf '%0200d/%0200d/%0200d/%0200d/%0160d' 0 0 0 0 0) && mkdir -p $p && echo yes > .git/hidden && touch $p/x && ln -s . s &&
			ln -s $p/../../../../../ſ/../1/.git/hidden result.txt && git add . && git commit --quiet -m link`, isYes},
		"link to a later file": {"ln -s . s && ln -s \u017f/../gates.pid result.txt && git add . && git commit --quiet -m link", `"test -e result.txt || test -L result.txt"`},
		"assume-unchanged":     {bad + "git update-index --assume-unchanged result.txt && echo yes > result.txt", isYes},
		"skip-worktree":        {bad + "git update-index --skip-worktree result.txt && echo yes > result.txt", isYes},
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
		"link into the clone":        {"echo yes > .git/hidden && ln -s ../1/.git/hidden result.txt && git add . && git commit --quiet -m link", isYes},
		"absolute link":              {`echo yes > .git/hidden && ln -s "$PWD/.git/hidden" result.txt && git add . && git commit --quiet -m link`, isYes},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(name, "link through") {
				sameName(t, "s", "\u017f")
				sameName(t, "\u00e9", "e\u0301")
			}
			f := newFixture(t)
			f.keepClones()
			f.checks(c.checks)
			f.workers(answer{Sh: c.sh})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseMerge)
			check := exec.Command("sh", "-c", strings.Trim(c.checks, `"`))
			check.Dir = f.path(1, "workers/1")
			if err := check.Run(); err != nil {
				t.Fatalf("the check does not pass in the clone: %v", err)
			}
			if j := f.steps(h, job.PhaseNext); j.CheckedHead != "" || j.Pass != 2 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// The base branch changed while the worker worked. Whatever the clone does
// to a merge, only a commit that has the base passes.
func TestBaseIsReallyMerged(t *testing.T) {
	for name, c := range map[string]struct {
		sh   string // what the worker does besides its work
		late string // and what happens once the new base is in the clone
		want any
	}{
		"graft":         {late: `mkdir -p .git/info && printf '%s %s\n' "$(git rev-parse HEAD)" "$(git rev-parse refs/new)" > .git/info/grafts`, want: job.PhaseReview},
		"shallow":       {late: `git rev-parse HEAD > .git/shallow`, want: job.PhaseReview},
		"merge options": {sh: `git config branch."$(git symbolic-ref --short HEAD)".mergeOptions '--strategy=ours --squash'`, want: job.PhaseReview},
		"hook":          {sh: `mkdir -p .git/hooks && printf '#!/bin/sh\nexit 1\n' > .git/hooks/pre-merge-commit && chmod +x .git/hooks/pre-merge-commit`, want: job.PhaseReview},
		"merge driver":  {sh: "echo mine > both.txt && git add . && git commit --quiet -m both && mkdir -p .git/info && echo '* merge=keep' > .git/info/attributes && git config merge.keep.driver true", want: job.PhaseNext},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			sh := work
			if c.sh != "" {
				sh += " && " + c.sh
			}
			f.workers(answer{Sh: sh})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseMerge)
			f.upstream("both.txt", "theirs\n")
			if c.late != "" {
				clone := f.path(1, "workers/1")
				git(t, clone, "fetch", "--quiet", f.origin, "main:refs/new")
				cmd := exec.Command("sh", "-c", c.late)
				cmd.Dir = clone
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			j := f.steps(h, c.want)
			if c.want != job.PhaseReview {
				if j.CheckedHead != "" || j.Pass != 2 {
					t.Errorf("job = %+v", j)
				}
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
// as revisions. Either may be one that the clone borrows from the task
// repository: a copy in the clone's own objects shadows that one.
func overwrite(first, second string) string {
	object := func(rev string) string {
		return `$(git rev-parse '` + rev + `' | sed 's|^..|.git/objects/&/|')`
	}
	borrowed := func(rev string) string {
		return `$(git rev-parse '` + rev + `' | sed "s|^..|$(cat .git/objects/info/alternates)/&/|")`
	}
	return `o="` + object(first) + `" && s="` + object(second) + `" && { test -f "$s" || s="` + borrowed(second) + `"; } && ` +
		`mkdir -p "$(dirname "$o")" && { chmod u+w "$o" 2>/dev/null; true; } && cp "$s" "$o"`
}

func TestObjectsOfTheCloneAreNotBelieved(t *testing.T) {
	// refs/factory/base is where the worker began, which is the base.
	const weak = "git update-ref refs/factory/base HEAD && echo weak > Taskfile.yml && git commit --quiet -am weak && "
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
			f.workers(answer{Sh: sh})
			h := f.started(planText("T"))
			// The job is stuck for the weak Taskfile, or the worker's work is
			// not taken.
			j := f.until(h, func(j job.Job) bool { return j.Stage == job.Stuck || j.Pass == 2 })
			stuck := j.Stage == job.Stuck && j.Next == at(job.PhaseNext)
			failed := j.Stage == job.Working && j.Phase == job.PhaseNext && j.Pieces[0].State == pieceFailed
			if !stuck && !failed || j.CheckedHead != "" {
				t.Errorf("job = %+v", j)
			}
			if exists(f.path(1, "checks-ran")) {
				t.Error("a check ran")
			}
		})
	}
}

// An inherited link leads somewhere else when the job changes what it goes
// through.
func TestInheritedLinks(t *testing.T) {
	for name, c := range map[string]struct {
		target, sh string
		want       job.Phase
	}{
		"led inside, leads outside": {"dir/../task/.git/hidden", "echo yes > .git/hidden && git rm --quiet -r dir && ln -s . dir && git add dir && git commit --quiet -m link", job.PhaseNext},
		"led inside, still does":    {"dir/keep", "echo yes > dir/keep && git commit --quiet -am work", job.PhaseReview},
		"led outside already":       {"../other/hidden", work, job.PhaseReview},
		"dangling":                  {"no/such/file", work, job.PhaseReview},
		"cannot be followed":        {strings.Repeat("x", 300) + "/../s/keep", work, job.PhaseNext},
		"leaves a missing name":     {"no/such/../../s/keep", work, job.PhaseReview},
		"loop":                      {"result.txt", work, job.PhaseReview},
		"led inside, leads outside by another name": {"build/../\u017f/../task/.git/hidden", "git rm --quiet -r s && ln -s . s && git add s && git commit --quiet -m link", job.PhaseNext},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			writeFile(t, filepath.Join(f.other, "s", "keep"), "kept\n")
			git(t, f.other, "add", "s")
			if strings.Contains(c.target, "\u017f") {
				sameName(t, "s", "\u017f")
			}
			if err := os.Symlink(c.target, filepath.Join(f.other, "result.txt")); err != nil {
				t.Fatal(err)
			}
			git(t, f.other, "add", "result.txt")
			f.upstream("dir/keep", "kept\n")
			f.workers(answer{Sh: c.sh})
			h := f.started(planText("T"))
			j := f.steps(h, job.PhaseVerify, c.want)
			if c.want == job.PhaseNext {
				contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "result.txt -> "+c.target)
			} else if j.CheckedHead == "" {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// A link of the base branch that leads outside is left alone, but the job may
// not use it.
func TestLinkThroughInheritedOne(t *testing.T) {
	f := newFixture(t)
	if err := os.Symlink("..", filepath.Join(f.other, "up")); err != nil {
		t.Fatal(err)
	}
	git(t, f.other, "add", "up")
	f.upstream("x.txt", "x")
	f.workers(answer{Sh: "echo yes > .git/hidden && ln -s up/workers/1/.git/hidden result.txt && git add . && git commit --quiet -m link"})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify, job.PhaseNext)
	contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "result.txt -> up/workers/1/.git/hidden")
}

// contentOf is every file below dir, with its mode and content.
func contentOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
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

// What the program does with a worker's clone must stay in there, wherever
// the clone's repository says its parts are.
func TestNothingIsWrittenToAnotherRepository(t *testing.T) {
	for name, c := range map[string]struct {
		sh   string
		want job.Phase
	}{
		"commondir":           {`echo "$victim/.git" > .git/commondir`, job.PhaseNext},
		"config":              {`ln -sf "$victim/.git/config" .git/config`, job.PhaseReview},
		"refs of the factory": {`mkdir -p .git/refs && rm -rf .git/refs/factory && ln -s "$victim/.git/refs/tags" .git/refs/factory`, job.PhaseReview},
		"commit graph":        {`git config fetch.writeCommitGraph true && mkdir -p .git/objects/info && ln -s "$victim/.git/objects/info/commit-graphs" .git/objects/info/commit-graphs`, job.PhaseReview},
		"reflog":              {`mkdir -p .git/logs && rm -f .git/logs/HEAD && ln -s "$victim/a.txt" .git/logs/HEAD`, job.PhaseReview},
		"ref storage":         {`git fetch --quiet "$victim" HEAD && git config core.repositoryFormatVersion 1 && git config extensions.refStorage "files://$victim/.git"`, job.PhaseNext},
		"hooks":               {`mkdir -p .git/refs/factory && rm -rf .git/hooks && ln -s "$victim/.git" .git/hooks && echo "ref: hooks/refs/heads/made" > .git/refs/factory/base`, job.PhaseReview},
		"in hooks":            {`mkdir -p .git/hooks .git/refs/factory && ln -s "$victim/.git" .git/hooks/v && echo "ref: hooks/v/refs/heads/made" > .git/refs/factory/base`, job.PhaseReview},
		"hooks of submodule":  {`mkdir -p .git/modules/x .git/refs/factory && ln -s "$victim/.git" .git/modules/x/hooks && echo "ref: modules/x/hooks/refs/heads/made" > .git/refs/factory/base`, job.PhaseReview},
		"hooks as alternates": {`mkdir -p .git/refs/factory && rm -rf .git/hooks && ln -s "$victim/.git" .git/hooks && echo "ref: hooks/objects/info/alternates" > .git/refs/factory/base`, job.PhaseReview},
		"reflog hard-linked":  {`ln -f "$victim/a.txt" .git/logs/HEAD`, job.PhaseReview},
		"embedded":            {`git clone --quiet "$victim" sub && git add sub && git commit --quiet -m sub && rm -rf sub/.git && echo "gitdir: $victim/.git" > sub/.git`, job.PhaseReview},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			victim := t.TempDir()
			git(t, victim, "init", "--quiet")
			git(t, victim, "config", "user.email", "victim@example.com")
			git(t, victim, "config", "user.signingKey", "victim-key")
			writeFile(t, filepath.Join(victim, "a.txt"), "a\n")
			git(t, victim, "add", ".")
			git(t, victim, "commit", "--quiet", "-m", "a")
			git(t, victim, "commit-graph", "write", "--split", "--reachable")
			git(t, victim, "checkout", "--quiet", "-b", "factory/1-retry-downloads")
			// So that git would refresh the index if it looked.
			os.Chtimes(filepath.Join(victim, "a.txt"), time.Unix(1e9, 0), time.Unix(1e9, 0))
			f.workers(answer{Sh: work + ` && victim='` + victim + `' && ` + c.sh})
			h := f.started(planText("T"))
			before := contentOf(t, victim)
			unchanged := func(step string) {
				t.Helper()
				after := contentOf(t, victim)
				for path, content := range after {
					if before[path] != content {
						t.Errorf("%s: %s is now %q, was %q", step, path, content, before[path])
					}
				}
				if len(after) < len(before) {
					t.Errorf("%s: files are gone", step)
				}
			}
			f.steps(h, job.PhaseMerge)
			unchanged("work")
			f.upstream("theirs.txt", "theirs")
			j := f.steps(h, c.want)
			unchanged("verify")
			if (j.CheckedHead != "") != (c.want == job.PhaseReview) || (j.CheckedHead != "") != exists(f.path(1, "verify/work.txt")) {
				t.Errorf("job = %+v", j)
			}
			// Work that cannot be taken is not merged.
			if c.want == job.PhaseNext && j.Pieces[0].State != pieceFailed {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// The owner's repository is another one, too.
func TestOwnersBranchIsNotChanged(t *testing.T) {
	for name, redirect := range map[string]string{
		"hooks":    `mkdir -p .git/refs/factory && rm -rf .git/hooks && ln -s "$owner/.git" .git/hooks && echo "ref: hooks/refs/heads/main" > .git/refs/factory/base`,
		"in hooks": `mkdir -p .git/hooks .git/refs/factory && ln -s "$owner/.git" .git/hooks/v && echo "ref: hooks/v/refs/heads/main" > .git/refs/factory/base`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git(t, f.owner, "commit", "--quiet", "--allow-empty", "-m", "not pushed")
			mine := git(t, f.owner, "rev-parse", "refs/heads/main")
			f.workers(answer{Sh: work + ` && owner='` + f.owner + `' && git fetch --quiet "$owner" main && ` + redirect})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseReview)
			if got := git(t, f.owner, "rev-parse", "refs/heads/main"); got != mine {
				t.Errorf("the owner's main is %s, was %s", got, mine)
			}
		})
	}
}

// A partial clone fetches what it lacks when git reads it, and writes the
// names it got into a file that may be anyone's.
func TestNothingIsFetchedLazily(t *testing.T) {
	const promisor = `git config core.repositoryformatversion 1 && git config extensions.partialClone x && git config remote.x.promisor true &&
		git config remote.x.url "$PWD/.git/src" && git config fetch.unpackLimit 1 && `
	const swap = `n=$(ls .git/objects/pack/*.promisor) && rm -f .git/objects/pack/* && for x in $n; do ln "$victim" "$x"; done`
	for name, sh := range map[string]string{
		"embedded": work + ` && git init --quiet sub && cd sub && echo a > a && git add a && git commit --quiet -m a && cd .. && git add sub && git commit --quiet -m sub && cd sub &&
			git clone --quiet --bare --no-hardlinks . .git/src && ` + promisor + `t=$(git rev-parse 'HEAD^{tree}') &&
			rm -f .git/objects/$(echo $t | cut -c1-2)/$(echo $t | cut -c3-) && git status >/dev/null && ` + swap,
		"other branch": work + ` && git clone --quiet --bare --no-hardlinks . .git/src && ` + promisor + `git checkout -q -b other && git commit --quiet --allow-empty -m o &&
			o=$(git rev-parse HEAD) && git push -q .git/src other && git checkout -q - && rm -f .git/objects/$(echo $o | cut -c1-2)/$(echo $o | cut -c3-) && git cat-file -e $o && ` + swap,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.keepClones()
			victim := filepath.Join(f.owner, "mine.txt")
			writeFile(t, victim, "the owner's notes\n")
			f.workers(answer{Sh: "victim='" + victim + "' && " + sh})
			h := f.started(planText("T"))
			f.until(h, func(j job.Job) bool { return j.Stage == job.Stuck || j.Phase == job.PhaseReview || j.Pass == 2 })
			if got := readFile(t, victim); got != "the owner's notes\n" {
				t.Errorf("the owner's file is %q", got)
			}
			names, err := filepath.Glob(f.path(1, "workers/1/.git/objects/pack/*.promisor"))
			embedded, err2 := filepath.Glob(f.path(1, "workers/1/sub/.git/objects/pack/*.promisor"))
			if err != nil || err2 != nil || len(names)+len(embedded) == 0 {
				t.Fatal("nothing is set up to be fetched, so this test proves nothing")
			}
		})
	}
}
