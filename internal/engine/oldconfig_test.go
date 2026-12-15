package engine

import (
	"errors"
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
