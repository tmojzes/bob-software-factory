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

// Whatever a builder does in its clone, the checks decide about what is
// committed. In each case the check passes in the clone, on content that the
// commit does not have.
func TestNothingInTheCloneFakesAPass(t *testing.T) {
	const isYes = `"grep -q yes result.txt"`
	// Only a file system that takes another spelling of a name for the same
	// lets these links lead anywhere.
	alias := func(name, spelled string) string {
		return "echo yes > .git/hidden && ln -s . " + name + " && ln -s " + spelled + "/../clone/.git/hidden result.txt && git add . && git commit --quiet -m link"
	}
	for name, c := range map[string]struct{ sh, checks string }{
		"link through another case": {alias("s", "\u017f"), isYes},
		"link through another form": {alias("\u00e9", "e\u0301"), isYes},
		"link through a later name": {alias("s", "build/../\u017f"), `"mkdir -p build && grep -q yes result.txt"`},
		"link through a long path": {`p=$(printf '%0200d/%0200d/%0200d/%0200d/%0160d' 0 0 0 0 0) && mkdir -p $p && echo yes > .git/hidden && touch $p/x && ln -s . s &&
			ln -s $p/../../../../../ſ/../clone/.git/hidden result.txt && git add . && git commit --quiet -m link`, isYes},
		"link to a later file": {"ln -s . s && ln -s \u017f/../checks.pid result.txt && git add . && git commit --quiet -m link", `"test -e result.txt || test -L result.txt"`},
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
		"link into the clone":        {"echo yes > .git/hidden && ln -s ../clone/.git/hidden result.txt && git add . && git commit --quiet -m link", isYes},
		"absolute link":              {`echo yes > .git/hidden && ln -s "$PWD/.git/hidden" result.txt && git add . && git commit --quiet -m link`, isYes},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(name, "link through") {
				sameName(t, "s", "\u017f")
				sameName(t, "\u00e9", "e\u0301")
			}
			f := newFixture(t)
			f.checks(c.checks)
			f.builder(answer{Sh: c.sh})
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
			f.builder(answer{Sh: sh})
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
			f.builder(answer{Sh: sh})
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

// An inherited link leads somewhere else when the job changes what it goes
// through.
func TestInheritedLinks(t *testing.T) {
	for name, c := range map[string]struct {
		target, sh string
		want       job.Stage
	}{
		"led inside, leads outside": {"dir/../clone/.git/hidden", "echo yes > .git/hidden && git rm --quiet -r dir && ln -s . dir && git add dir && git commit --quiet -m link", job.Building},
		"led inside, still does":    {"dir/keep", "echo yes > dir/keep && git commit --quiet -am work", job.Reviewing},
		"led outside already":       {"../other/hidden", work, job.Reviewing},
		"dangling":                  {"no/such/file", work, job.Reviewing},
		"cannot be followed":        {strings.Repeat("x", 300) + "/../s/keep", work, job.Building},
		"leaves a missing name":     {"no/such/../../s/keep", work, job.Reviewing},
		"loop":                      {"result.txt", work, job.Reviewing},
		"led inside, leads outside by another name": {"build/../\u017f/../clone/.git/hidden", "git rm --quiet -r s && ln -s . s && git add s && git commit --quiet -m link", job.Building},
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
			f.builder(answer{Sh: c.sh})
			h := f.building(specText("T"))
			j := f.steps(h, job.Checking, c.want)
			if c.want == job.Building {
				contains(t, readFile(t, f.path(1, "rounds/1/findings.md")), "result.txt -> "+c.target)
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
	f.builder(answer{Sh: "echo yes > .git/hidden && ln -s up/clone/.git/hidden result.txt && git add . && git commit --quiet -m link"})
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Building)
	contains(t, readFile(t, f.path(1, "rounds/1/findings.md")), "result.txt -> up/clone/.git/hidden")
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

// refStorageURI tells whether the git here accepts extensions.refStorage as a
// files:// URI, which git 2.54 added. On an older git every command in such a
// repository refuses the config, so the clone cannot be used at all.
func refStorageURI(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "--quiet")
	git(t, dir, "config", "core.repositoryFormatVersion", "1")
	git(t, dir, "config", "extensions.refStorage", "files://"+filepath.Join(dir, ".git"))
	return exec.Command("git", "-C", dir, "rev-parse", "--show-ref-format").Run() == nil
}

// What the program does in a clone must stay in there, wherever the clone's
// repository says its parts are.
func TestNothingIsWrittenToAnotherRepository(t *testing.T) {
	uriRefStorage := refStorageURI(t)
	for name, c := range map[string]struct {
		sh   string
		want job.Stage
	}{
		"commondir":           {`echo "$victim/.git" > .git/commondir`, job.Building},
		"config":              {`ln -sf "$victim/.git/config" .git/config`, job.Reviewing},
		"refs of the factory": {`rm -rf .git/refs/factory && ln -s "$victim/.git/refs/tags" .git/refs/factory`, job.Reviewing},
		"commit graph":        {`git config fetch.writeCommitGraph true && mkdir -p .git/objects/info && ln -s "$victim/.git/objects/info/commit-graphs" .git/objects/info/commit-graphs`, job.Reviewing},
		"reflog":              {`mkdir -p .git/logs && rm -f .git/logs/HEAD && ln -s "$victim/a.txt" .git/logs/HEAD`, job.Reviewing},
		"ref storage":         {`git fetch --quiet "$victim" HEAD && git config core.repositoryFormatVersion 1 && git config extensions.refStorage "files://$victim/.git"`, job.Building},
		"hooks":               {`rm -rf .git/hooks && ln -s "$victim/.git" .git/hooks && echo "ref: hooks/refs/heads/made" > .git/refs/factory/base`, job.Reviewing},
		"in hooks":            {`mkdir -p .git/hooks && ln -s "$victim/.git" .git/hooks/v && echo "ref: hooks/v/refs/heads/made" > .git/refs/factory/base`, job.Reviewing},
		"hooks of submodule":  {`mkdir -p .git/modules/x && ln -s "$victim/.git" .git/modules/x/hooks && echo "ref: modules/x/hooks/refs/heads/made" > .git/refs/factory/base`, job.Reviewing},
		"hooks as alternates": {`rm -rf .git/hooks && ln -s "$victim/.git" .git/hooks && echo "ref: hooks/objects/info/alternates" > .git/refs/factory/base`, job.Reviewing},
		"reflog hard-linked":  {`ln -f "$victim/a.txt" .git/logs/HEAD`, job.Reviewing},
		"embedded":            {`git clone --quiet "$victim" sub && git add sub && git commit --quiet -m sub && rm -rf sub/.git && echo "gitdir: $victim/.git" > sub/.git`, job.Reviewing},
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
			f.builder(answer{Sh: work + ` && victim='` + victim + `' && ` + c.sh})
			h := f.building(specText("T"))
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
			if err := f.step(h); err != nil {
				t.Fatal(err)
			}
			unchanged("build")
			f.upstream("theirs.txt", "theirs")
			if f.job(1).Stage == job.Checking {
				if err := f.step(h); err != nil {
					t.Fatal(err)
				}
			}
			unchanged("check")
			// Before git 2.54 the URI is not a valid extension, so the clone
			// cannot be used and the job correctly ends stuck. The victim is
			// unchanged either way, which is what the test is for.
			want := c.want
			if name == "ref storage" && !uriRefStorage {
				want = job.Stuck
			}
			j := f.job(1)
			if j.Stage != want || (j.Stage != job.Stuck && (j.CheckedHead != "") != exists(f.path(1, "verify/work.txt"))) {
				t.Errorf("job = %+v", j)
			}
			if name == "ref storage" && !uriRefStorage && (j.Next != job.Building || !strings.Contains(j.StuckReason, "clone cannot be used")) {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// The owner's repository is another one, too.
func TestOwnersBranchIsNotChanged(t *testing.T) {
	for name, redirect := range map[string]string{
		"hooks":    `rm -rf .git/hooks && ln -s "$owner/.git" .git/hooks && echo "ref: hooks/refs/heads/main" > .git/refs/factory/base`,
		"in hooks": `mkdir -p .git/hooks && ln -s "$owner/.git" .git/hooks/v && echo "ref: hooks/v/refs/heads/main" > .git/refs/factory/base`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git(t, f.owner, "commit", "--quiet", "--allow-empty", "-m", "not pushed")
			mine := git(t, f.owner, "rev-parse", "refs/heads/main")
			f.builder(answer{Sh: work + ` && owner='` + f.owner + `' && git fetch --quiet "$owner" main && ` + redirect})
			h := f.building(specText("T"))
			for range 2 {
				if f.job(1).Stage == job.Stuck {
					break
				}
				if err := f.step(h); err != nil {
					t.Fatal(err)
				}
			}
			if got := git(t, f.owner, "rev-parse", "refs/heads/main"); got != mine {
				t.Errorf("the owner's main is %s, was %s", got, mine)
			}
			if j := f.job(1); j.Stage != job.Reviewing {
				t.Errorf("job = %+v", j)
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
			victim := filepath.Join(f.owner, "mine.txt")
			writeFile(t, victim, "the owner's notes\n")
			f.builder(answer{Sh: "victim='" + victim + "' && " + sh})
			h := f.building(specText("T"))
			if err := f.step(h); err != nil {
				t.Fatal(err)
			}
			if f.job(1).Stage == job.Checking {
				if err := f.step(h); err != nil {
					t.Fatal(err)
				}
			}
			if got := readFile(t, victim); got != "the owner's notes\n" {
				t.Errorf("the owner's file is %q", got)
			}
			names, err := filepath.Glob(f.path(1, "clone/.git/objects/pack/*.promisor"))
			embedded, err2 := filepath.Glob(f.path(1, "clone/sub/.git/objects/pack/*.promisor"))
			if err != nil || err2 != nil || len(names)+len(embedded) == 0 {
				t.Fatal("nothing is set up to be fetched, so this test proves nothing")
			}
		})
	}
}
