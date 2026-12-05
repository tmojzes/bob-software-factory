package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// noAutoPublish makes the base branch wait for the owner before publishing.
func (f *fixture) noAutoPublish() {
	f.t.Helper()
	f.upstream(".factory.yml", strings.Replace(testConfig, "auto-publish: true", "auto-publish: false", 1))
}

// TestRunStopsAtReady: a job whose checks and reviews pass ends at Ready, not
// Publishing, and the run goes on with the other jobs. With auto-publish it
// goes on to pr-open as it used to.
func TestRunStopsAtReady(t *testing.T) {
	t.Run("waits for the owner", func(t *testing.T) {
		f := newFixture(t)
		f.noAutoPublish()
		f.forge()
		f.bobs(works, nil)
		f.approved()
		f.approved()
		f.run()
		for id := 1; id <= 2; id++ {
			j := f.job(id)
			if j.Stage != job.Ready || j.Round != 1 || j.CheckedHead == "" || j.ReviewedHead != j.CheckedHead || j.PRURL != "" {
				t.Errorf("job %+v", j)
			}
		}
		if f.pushes() != nil || created(t) != 0 {
			t.Errorf("it was published: pushes %v, %d PRs", f.pushes(), created(t))
		}
		contains(t, f.out.String(), "job 1 (retry downloads): ready, round 1", "job 2 (retry downloads): ready, round 1")
		if got := f.needs(1); got != "open the PR (yours)" {
			t.Errorf("needs you %q", got)
		}
	})
	t.Run("auto-publish", func(t *testing.T) {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		f.approved()
		f.run()
		f.published(1)
		if j := f.job(1); j.Stage != job.PROpen {
			t.Errorf("job = %+v", j)
		}
	})
}

// TestReworkFromReady: the owner sending a ready job back starts it over with
// the builder, with its rounds and token budget renewed and the note for the
// builder. A new commit is checked and reviewed again.
func TestReworkFromReady(t *testing.T) {
	f := newFixture(t)
	f.noAutoPublish()
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.run()
	before := f.job(1)
	if before.Stage != job.Ready {
		t.Fatalf("job = %+v", before)
	}
	f.change(1, func(j *job.Job) { j.BaseReturns = 2 })
	f.bobs(works, nil)
	j := f.mustRework(1, "  use a timeout\n")
	if j.Stage != job.Rework || j.Next != job.Building || !slices.Equal(j.Notes, []string{"use a timeout"}) {
		t.Errorf("job = %+v", j)
	}
	if j.RoundsLeft != 3 || j.CostBudget != before.Cost+tokens(20) || j.BaseReturns != 0 {
		t.Errorf("job = %+v", j)
	}
	if j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" {
		t.Errorf("earlier results still count: %+v", j)
	}
	f.run()
	j = f.job(1)
	if j.Stage != job.Ready || j.Round != 2 {
		t.Fatalf("job = %+v", j)
	}
	builders := callsTo(t, "builder")
	if len(builders) != 1 || !strings.Contains(builders[0].Prompt, "use a timeout") {
		t.Errorf("builder calls = %+v", builders)
	}
	if len(callsTo(t, "reviewer")) != 3 {
		t.Errorf("the reviews were not made again: %+v", calls(t))
	}
	// And from there the owner can publish it.
	f.forge()
	if err := f.engine.Publish(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.published(1)
}
