package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// oldConfig is a .factory.yml in the format of an older factory.
const oldConfig = "language: go\nchecks: [\"true\"]\nmodels: { builder: builder-model, reviewer: reviewer-model }\nbase: main\n"

// A job checked under a repo config that cannot be used any more, as one in
// an older format, goes back to its gates under the config there is now. It
// does not halt the run, and nothing is pushed before that.
func TestCheckedUnderAnUnusableConfig(t *testing.T) {
	for name, reworked := range map[string]bool{"publishing": false, "stuck and reworked": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			h := f.publishingJob()
			f.upstream(".factory.yml", oldConfig)
			old := git(t, f.other, "rev-parse", "HEAD")
			f.upstream(".factory.yml", testConfig+"# the current one\n")
			git(t, f.owner, "fetch", "--quiet", "origin")
			f.set(h, func(j *job.Job) {
				j.CheckedBase = old
				if reworked {
					j.Stage, j.Next, j.StuckReason = job.Stuck, job.Publishing, "refused"
				}
			})
			h.Release()
			if reworked {
				if err := f.engine.Rework(t.Context(), 1, ""); err != nil {
					t.Fatal(err)
				}
			}
			f.forge()
			f.bobs(nil, nil)
			if err := f.engine.Run(t.Context()); err != nil {
				t.Fatalf("the run halted: %v", err)
			}
			contains(t, f.out.String(), "back to the checks", "the config at "+old[:12]+" that the job was checked with cannot be used", "the config is from an older factory")
			if n := strings.Count(f.out.String(), "back to the checks"); n != 1 {
				t.Errorf("back to the checks %d times:\n%s", n, f.out)
			}
			f.published(1)
			if j := f.job(1); j.CheckedBase == old {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// The first step of publishing that finds the config unusable pushes nothing.
func TestUnusableConfigPushesNothing(t *testing.T) {
	f := newFixture(t)
	h := f.publishingJob()
	f.upstream(".factory.yml", oldConfig)
	old := git(t, f.other, "rev-parse", "HEAD")
	f.upstream(".factory.yml", testConfig+"# the current one\n")
	git(t, f.owner, "fetch", "--quiet", "origin")
	f.set(h, func(j *job.Job) { j.CheckedBase = old })
	fakebin.GHScript(t, nil)
	err := f.engine.publishStep(t.Context(), h, f.config())
	if !errors.Is(err, errUnproven) || isOwnFault(err) {
		t.Errorf("err = %v", err)
	}
	contains(t, err.Error(), "the config at "+old[:12]+" that the job was checked with cannot be used", "the config is from an older factory")
	if f.pushes() != nil || len(fakebin.GHCalls(t)) != 0 || git(t, f.origin, "branch", "--list", "factory/*") != "" {
		t.Error("it was published")
	}
	if j := f.job(1); j.Stage != job.Publishing || j.PushedHead != "" || j.PushingHead != "" {
		t.Errorf("job = %+v", j)
	}
}

// A config in the format of an older factory stops every command that reads
// it: no job moves, the gateway is not asked, and the error names the file
// once and says what to change.
func TestOldConfigStopsWork(t *testing.T) {
	for name, setup := range map[string]func(f *fixture) (drop func() (named string)){
		"repo": func(f *fixture) func() string {
			return func() string {
				f.upstream(".factory.yml", oldConfig)
				return ".factory.yml on origin/main"
			}
		},
		"local": func(f *fixture) func() string {
			path := filepath.Join(f.local(localConfig), "factory.yml")
			return func() string {
				writeFile(f.t, path, oldConfig)
				return path
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			drop := setup(f)
			f.bobs(nil, nil)
			f.approved()
			f.specReady(specText("T"))
			named := drop()
			for what, err := range map[string]error{"Run": f.engine.Run(t.Context()), "Approve": f.engine.Approve(t.Context(), 2)} {
				// A halted run says on a line of its own to run again.
				line, _, _ := strings.Cut(fmt.Sprint(err), "\n")
				if err == nil || strings.Count(err.Error(), named) != 1 || !strings.Contains(line, named+": the config is from an older factory, change: ") {
					t.Errorf("%s: err = %q, want one line naming %s once, and the fix", what, err, named)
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
