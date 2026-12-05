package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// localConfig is a local factory.yml with one check and one reviewer.
const localConfig = `language: go
checks: ["echo local"]
reviewers: [security]
models: { builder: builder-model, reviewer: reviewer-model }
auto-publish: true
protected: [Taskfile.yml]
limits: { rounds: 3, step-timeout: 30s, step-tokens: 5000, step-turns: 2, job-tokens: 20000 }
`

// local gives the engine a local config directory with this factory.yml, and
// returns the directory. Jobs are then made anew, not from the template.
func (f *fixture) local(content string) string {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "local")
	writeFile(f.t, filepath.Join(dir, "factory.yml"), content)
	f.engine.LocalConfig = dir
	f.moved, f.cfg = true, nil
	return dir
}

// removeUpstream removes a file from the origin's main branch.
func (f *fixture) removeUpstream(path string) {
	f.t.Helper()
	f.moved = true
	git(f.t, f.other, "rm", "--quiet", "--", path)
	git(f.t, f.other, "commit", "--quiet", "-m", "remove "+path)
	git(f.t, f.other, "push", "--quiet", "origin", "HEAD:main")
}

// ran are the commands of the checks of the job's first round.
func (f *fixture) ran(id int) string {
	f.t.Helper()
	return readFile(f.t, f.path(id, "rounds/1/checks/checks.json"))
}

func TestLocalConfigWins(t *testing.T) {
	f := newFixture(t)
	f.removeUpstream(".factory.yml")
	// The owner's working copy is not read either.
	writeFile(t, filepath.Join(f.owner, ".factory.yml"), "{")
	f.local(localConfig)
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.run()
	f.published(1)
	if n, security := len(callsTo(t, "reviewer")), len(callsTo(t, "reviewer security")); n != 1 || security != 1 {
		t.Errorf("%d reviewer calls, %d of security", n, security)
	}
	contains(t, f.ran(1), `"command": "echo local"`)
	if n := strings.Count(f.ran(1), `"command"`); n != 1 {
		t.Errorf("%d checks ran:\n%s", n, f.ran(1))
	}
	if j := f.job(1); !strings.HasPrefix(j.ConfigHash, "local:") {
		t.Errorf("job = %+v", j)
	}
}

func TestLocalConfigWinsOverRepo(t *testing.T) {
	f := newFixture(t)
	f.checks(`"echo repo; false"`)
	f.local(localConfig)
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.run()
	f.published(1)
	if text := f.ran(1); strings.Contains(text, "echo repo") || !strings.Contains(text, "echo local") {
		t.Errorf("checks.json:\n%s", text)
	}
}

func TestLocalReviewers(t *testing.T) {
	f := newFixture(t)
	f.upstream(".factory/reviewers/security.md", "Look as the repo says.\n")
	dir := f.local(localConfig)
	writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look as the owner says.\n")
	f.bobs(works, nil)
	f.steps(f.building(specText("T")), job.Checking, job.Reviewing, job.Publishing)
	calls := callsTo(t, "reviewer security")
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "as the owner says") || strings.Contains(calls[0].Prompt, "as the repo says") {
		t.Errorf("calls = %+v", calls)
	}
}

// A reviewer that the local config names has to be in the local directory,
// or built in.
func TestLocalReviewerMissing(t *testing.T) {
	f := newFixture(t)
	f.upstream(".factory/reviewers/extra.md", "Look.\n")
	dir := f.local(strings.Replace(localConfig, "[security]", "[extra]", 1))
	f.bobs(works, nil)
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Reviewing)
	err := f.step(h)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "reviewers")) || strings.Contains(err.Error(), ".factory/") {
		t.Fatalf("err = %v, want one naming %s", err, filepath.Join(dir, "reviewers"))
	}
	if j := f.job(1); j.Stage != job.Reviewing || len(callsTo(t, "reviewer")) != 0 {
		t.Errorf("job = %+v", j)
	}
}

func TestLocalConfigEditedAfterChecks(t *testing.T) {
	edits := map[string]func(t *testing.T, dir string){
		"factory.yml": func(t *testing.T, dir string) {
			path := filepath.Join(dir, "factory.yml")
			writeFile(t, path, readFile(t, path)+"# edited\n")
		},
		"reviewer file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look closer.\n")
		},
		"new reviewer file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look.\n")
		},
	}
	for name, edit := range edits {
		for _, stage := range []job.Stage{job.Reviewing, job.Publishing} {
			t.Run(name+" while "+string(stage), func(t *testing.T) {
				f := newFixture(t)
				dir := f.local(localConfig)
				if name != "new reviewer file" {
					writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look.\n")
				}
				fakebin.GHScript(t, nil)
				f.bobs(works, nil)
				h := f.building(specText("T"))
				f.steps(h, job.Checking, job.Reviewing)
				if stage == job.Publishing {
					f.steps(h, job.Publishing)
				}
				before := f.job(1)
				reviews := len(callsTo(t, "reviewer"))
				edit(t, dir)
				f.cfg = nil
				j := f.steps(h, job.Checking)
				if j.CheckedHead != "" || j.ConfigHash != "" || j.Round != before.Round || j.RoundsLeft != before.RoundsLeft || j.BaseReturns != 0 {
					t.Errorf("job = %+v", j)
				}
				if n := len(callsTo(t, "reviewer")); n != reviews {
					t.Errorf("%d reviewer calls, want %d", n, reviews)
				}
				if len(f.pushes()) != 0 || len(fakebin.GHCalls(t)) != 0 {
					t.Errorf("pushed %v, gh calls %+v", f.pushes(), fakebin.GHCalls(t))
				}
				contains(t, f.out.String(), "the config has changed since the checks")
				// The checks record the config as it is now.
				if j := f.steps(h, job.Reviewing, job.Publishing); j.ConfigHash == before.ConfigHash || !strings.HasPrefix(j.ConfigHash, "local:") {
					t.Errorf("job = %+v, before %+v", j, before)
				}
			})
		}
	}
}

func TestSwitchingConfigCountsAsChange(t *testing.T) {
	for _, stage := range []job.Stage{job.Reviewing, job.Publishing} {
		t.Run("to local while "+string(stage), func(t *testing.T) {
			f := newFixture(t)
			fakebin.GHScript(t, nil)
			f.bobs(works, nil)
			h := f.jobThrough(job.Checking, job.Reviewing)
			if stage == job.Publishing {
				f.steps(h, job.Publishing)
			}
			f.local(localConfig)
			j := f.steps(h, job.Checking)
			if j.CheckedHead != "" || len(f.pushes()) != 0 || len(fakebin.GHCalls(t)) != 0 {
				t.Errorf("job = %+v", j)
			}
			if j := f.steps(h, job.Reviewing); !strings.HasPrefix(j.ConfigHash, "local:") {
				t.Errorf("job = %+v", j)
			}
		})
		t.Run("to the repo's while "+string(stage), func(t *testing.T) {
			f := newFixture(t)
			dir := f.local(localConfig)
			fakebin.GHScript(t, nil)
			f.bobs(works, nil)
			h := f.building(specText("T"))
			f.steps(h, job.Checking, job.Reviewing)
			if stage == job.Publishing {
				f.steps(h, job.Publishing)
			}
			if err := os.Remove(filepath.Join(dir, "factory.yml")); err != nil {
				t.Fatal(err)
			}
			f.cfg = nil
			j := f.steps(h, job.Checking)
			if j.CheckedHead != "" || len(f.pushes()) != 0 || len(fakebin.GHCalls(t)) != 0 {
				t.Errorf("job = %+v", j)
			}
			if j := f.steps(h, job.Reviewing); j.ConfigHash != "" {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// A saved review counts only for the config that the job was checked with.
func TestSavedReviewsOnlyCountForTheSameConfig(t *testing.T) {
	f := newFixture(t)
	f.local(localConfig)
	f.bobs(works, nil)
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Reviewing)
	before := f.job(1)
	f.steps(h, job.Publishing)
	f.set(h, func(j *job.Job) { *j = before })
	saved := f.path(1, "rounds/1/review-security.json")
	var review map[string]any
	if err := json.Unmarshal([]byte(readFile(t, saved)), &review); err != nil {
		t.Fatal(err)
	}
	if review["Config"] != before.ConfigHash {
		t.Fatalf("saved review = %v", review)
	}
	review["Config"] = "local:other"
	data, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, saved, string(data))
	f.steps(h, job.Publishing)
	if n := len(callsTo(t, "reviewer security")); n != 2 {
		t.Errorf("%d calls", n)
	}
}

func TestBadLocalConfig(t *testing.T) {
	for name, bad := range map[string]func(t *testing.T, path string) (named string){
		"does not parse": func(t *testing.T, path string) string { writeFile(t, path, "checks: [\n"); return path },
		"unknown key":    func(t *testing.T, path string) string { writeFile(t, path, localConfig+"bogus: 1\n"); return path },
		"invalid":        func(t *testing.T, path string) string { writeFile(t, path, "language: go\nbase: main\n"); return path },
		"a directory": func(t *testing.T, path string) string {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a broken link": func(t *testing.T, path string) string {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("nowhere", path); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a broken link as the directory": func(t *testing.T, path string) string {
			dir := filepath.Dir(path)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("nowhere", dir); err != nil {
				t.Fatal(err)
			}
			return dir
		},
		"too large": func(t *testing.T, path string) string {
			writeFile(t, path, localConfig+"#"+strings.Repeat("x", 1<<20)+"\n")
			return path
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.local(localConfig)
			f.bobs(nil, nil)
			f.approved()
			f.specReady(specText("T"))
			named := bad(t, filepath.Join(dir, "factory.yml"))
			for what, err := range map[string]error{"Run": f.engine.Run(t.Context()), "Approve": f.engine.Approve(t.Context(), 2)} {
				if err == nil || strings.Count(err.Error(), named) != 1 || strings.Contains(err.Error(), ".factory.yml") {
					t.Errorf("%s: err = %v, want one naming %s once", what, err, named)
				}
			}
			if one, two := f.job(1), f.job(2); one.Stage != job.Approved || two.Stage != job.SpecReady {
				t.Errorf("jobs = %+v, %+v", one, two)
			}
			if n := len(calls(t)); n != 0 {
				t.Errorf("%d calls of bob", n)
			}
		})
	}
}

func TestLocalBaseMissing(t *testing.T) {
	f := newFixture(t)
	dir := f.local("base: nope\n" + localConfig)
	f.specReady(specText("T"))
	for name, err := range map[string]error{"Run": f.engine.Run(t.Context()), "Approve": f.engine.Approve(t.Context(), 1)} {
		if err == nil || !strings.Contains(err.Error(), "nope") || !strings.Contains(err.Error(), filepath.Join(dir, "factory.yml")) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if j := f.job(1); j.Stage != job.SpecReady {
		t.Errorf("job = %+v", j)
	}
}

func TestRepoConfigUnchanged(t *testing.T) {
	for name, dir := range map[string]func(t *testing.T) string{
		"no directory":    func(t *testing.T) string { return filepath.Join(t.TempDir(), "none") },
		"empty directory": func(t *testing.T) string { return t.TempDir() },
		"none":            func(t *testing.T) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.LocalConfig = dir(t)
			f.forge()
			f.bobs(works, nil)
			f.approved()
			f.run()
			f.published(1)
			if j := f.job(1); j.ConfigHash != "" || len(callsTo(t, "reviewer")) != 3 {
				t.Errorf("job = %+v", j)
			}
			contains(t, f.ran(1), `"command": "true"`)
		})
	}
}

// The proof itself needs the config that the job was checked with, and
// reviews made under it.
func TestProofNeedsTheSameConfig(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *job.Handle, string) {
		f := newFixture(t)
		dir := f.local(localConfig)
		fakebin.GHScript(t, nil)
		f.bobs(works, nil)
		h := f.building(specText("T"))
		f.steps(h, job.Checking, job.Reviewing, job.Publishing)
		return f, h, dir
	}
	t.Run("review under another", func(t *testing.T) {
		f, h, _ := setup(t)
		saved := f.path(1, "rounds/1/review-security.json")
		var review map[string]any
		if err := json.Unmarshal([]byte(readFile(t, saved)), &review); err != nil {
			t.Fatal(err)
		}
		review["Config"] = "local:other"
		data, err := json.Marshal(review)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, saved, string(data))
		if err := f.step(h); !errors.Is(err, errUnproven) {
			t.Errorf("err = %v", err)
		}
		if len(f.pushes()) != 0 || len(fakebin.GHCalls(t)) != 0 {
			t.Error("published")
		}
	})
	t.Run("edited", func(t *testing.T) {
		f, h, dir := setup(t)
		h.Job = f.job(1)
		writeFile(t, filepath.Join(dir, "factory.yml"), localConfig+"# edited\n")
		if _, err := f.engine.prove(t.Context(), h, "main"); !errors.Is(err, errUnproven) {
			t.Errorf("err = %v", err)
		}
	})
}

// A link that leads nowhere in place of the reviewers' directory is not
// "no reviewer files": the built-ins would be used instead.
func TestLocalReviewersBrokenLink(t *testing.T) {
	f := newFixture(t)
	dir := f.local(localConfig)
	writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look.\n")
	f.bobs(works, nil)
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Reviewing)
	reviewers := filepath.Join(dir, "reviewers")
	if err := os.RemoveAll(reviewers); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", reviewers); err != nil {
		t.Fatal(err)
	}
	if err := f.step(h); err == nil || !strings.Contains(err.Error(), reviewers) {
		t.Errorf("err = %v, want one naming %s", err, reviewers)
	}
	if j := f.job(1); j.Stage != job.Reviewing || len(callsTo(t, "reviewer")) != 0 {
		t.Errorf("job = %+v", j)
	}
}

// The reviewers get the instructions that were read with the config, and
// only if that is the one the job was checked with: an edit after the review
// step has looked at the config is not what they read.
func TestReviewersPinnedToTheCheckedConfig(t *testing.T) {
	f := newFixture(t)
	dir := f.local(localConfig)
	writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look as checked.\n")
	f.bobs(works, nil)
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Reviewing)
	got, err := f.engine.reviewers(t.Context(), f.job(1), "main")
	if err != nil || len(got) != 1 || got[0].Instructions != "Look as checked.\n" {
		t.Fatalf("reviewers = %+v, %v", got, err)
	}
	writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look as edited.\n")
	if got, err := f.engine.reviewers(t.Context(), f.job(1), "main"); !errors.Is(err, errConfigChanged) {
		t.Errorf("reviewers = %+v, %v; want %v", got, err, errConfigChanged)
	}
}

// What a saved review was told to look for has to be what the reviewer is
// told now, with either config.
func TestProofNeedsTheSameInstructions(t *testing.T) {
	for _, mode := range []string{"repo", "local"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			fakebin.GHScript(t, nil)
			f.bobs(works, nil)
			var h *job.Handle
			if mode == "local" {
				dir := f.local(localConfig)
				writeFile(t, filepath.Join(dir, "reviewers", "security.md"), "Look.\n")
				h = f.building(specText("T"))
				f.steps(h, job.Checking, job.Reviewing, job.Publishing)
			} else {
				h = f.publishingJob()
			}
			saved := f.path(1, "rounds/1/review-security.json")
			var review map[string]any
			if err := json.Unmarshal([]byte(readFile(t, saved)), &review); err != nil {
				t.Fatal(err)
			}
			review["Instructions"] = hashOf("Look less.\n")
			data, err := json.Marshal(review)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, saved, string(data))
			if err := f.step(h); !errors.Is(err, errUnproven) {
				t.Errorf("err = %v", err)
			}
			if len(f.pushes()) != 0 || len(fakebin.GHCalls(t)) != 0 {
				t.Error("published")
			}
		})
	}
}

// A config that changes while the job's checks run is not recorded, and the
// job does not go round between its checks and its reviews.
func TestConfigChangedDuringChecks(t *testing.T) {
	for name, check := range map[string]string{
		"appended": "echo x >> '%s'",
		"written":  "echo Look. > '%s'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.local(localConfig)
			file := filepath.Join(dir, "reviewers", "security.md")
			if name == "appended" {
				writeFile(t, file, "Look.\n")
			} else if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "factory.yml"), strings.Replace(localConfig, `"echo local"`, `"`+fmt.Sprintf(check, file)+`"`, 1))
			f.bobs(works, nil)
			h := f.building(specText("T"))
			j := f.steps(h, job.Checking, job.Stuck)
			if j.Next != job.Checking || j.CheckedHead != "" || j.ConfigHash != "" || !strings.Contains(j.StuckReason, "changed while") {
				t.Errorf("job = %+v", j)
			}
			// What the job's code wrote would be there again: trying again is
			// not to look safe.
			contains(t, j.StuckReason, dir, "look at them before `factory rework 1`")
			for _, not := range []string{"each time", "try again"} {
				if strings.Contains(strings.ToLower(j.StuckReason), not) {
					t.Errorf("the reason says %q: %s", not, j.StuckReason)
				}
			}
			if n := len(callsTo(t, "reviewer")); n != 0 {
				t.Errorf("%d reviewer calls", n)
			}
		})
	}
}

// A config that changes after the review step has looked at it, but before
// the reviewers are read with it, sends the job back to its checks too.
func TestConfigChangedBeforeTheReviewers(t *testing.T) {
	f := newFixture(t)
	dir := f.local(localConfig)
	f.bobs(works, nil)
	h := f.building(specText("T"))
	before := f.steps(h, job.Checking, job.Reviewing)
	// Git makes the new verify directory between the two looks.
	real, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	bin, edited := t.TempDir(), filepath.Join(t.TempDir(), "edited")
	writeFile(t, filepath.Join(bin, "git"), `#!/bin/sh
case "$(pwd -P)" in */verify.new)
	if [ ! -e '`+edited+`' ]; then touch '`+edited+`'; echo '# edited' >> '`+filepath.Join(dir, "factory.yml")+`'; fi;;
esac
exec '`+filepath.Join(real, "git")+`' "$@"
`)
	if err := os.Chmod(filepath.Join(bin, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	j := f.steps(h, job.Checking)
	if !exists(edited) {
		t.Fatal("the config was not edited during the step")
	}
	if j.CheckedHead != "" || j.ConfigHash != "" || j.Round != before.Round || j.RoundsLeft != before.RoundsLeft || j.BaseReturns != 0 {
		t.Errorf("job = %+v, before %+v", j, before)
	}
	if n := len(callsTo(t, "reviewer")); n != 0 {
		t.Errorf("%d reviewer calls", n)
	}
	contains(t, f.out.String(), "back to the checks: the config has changed since the checks")
}
