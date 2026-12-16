package cli

import (
	"slices"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// gatedConfig is testConfig without auto-publish: the owner opens the PR.
const gatedConfig = `base: main
gates: ["true"]
gateway: { profile: litellm }
models: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }
limits: { rounds: 1, step-timeout: 60s }
`

// TestPublishCommand: factory publish opens the PR for a job that is ready,
// and on any other stage it says which stage the job is in.
func TestPublishCommand(t *testing.T) {
	f := newFixture(t)
	f.upstream(map[string]string{".factory.yml": gatedConfig})
	t.Setenv("BOB_API_KEY", testKey)
	f.bobs()
	f.forge("OPEN")

	f.want(0, "add", "retry downloads")
	f.want(0, "plan")
	f.want(0, "approve", "1")
	f.want(0, "run")
	if j := f.job(1); j.Stage != job.Ready || j.PRURL != "" {
		t.Fatalf("job = %+v", j)
	}
	if branches := created(t); len(branches) != 0 {
		t.Fatalf("a PR was opened: %q", branches)
	}
	contains(t, f.want(0, "status").stdout, "ready", "open the PR (yours)")

	r := f.want(0, "publish", "1")
	contains(t, r.stdout, prURL(1))
	j := f.job(1)
	if j.Stage != job.PROpen || j.PRURL != prURL(1) {
		t.Errorf("job = %+v", j)
	}
	if got := created(t); !slices.Equal(got, []string{"factory/1-retry-downloads"}) {
		t.Errorf("PRs for %q", got)
	}

	// Now it is not ready, and neither is a job that is stuck.
	oneLineWith(t, f.want(1, "publish", "1").stderr, "job 1", "stage pr-open")
	f.add("also retry downloads", job.Stuck)
	oneLineWith(t, f.want(1, "publish", "2").stderr, "job 2", "stage stuck")
	if j := f.job(2); j.Stage != job.Stuck {
		t.Errorf("job = %+v", j)
	}
}

// TestPublishPlanEditedWhileReady: if the plan changes while the job waits,
// publishing sends it back to be approved, as a run does, rather than giving
// advice that cannot work.
func TestPublishPlanEditedWhileReady(t *testing.T) {
	f := newFixture(t)
	f.upstream(map[string]string{".factory.yml": gatedConfig})
	t.Setenv("BOB_API_KEY", testKey)
	f.bobs()
	f.forge("OPEN")

	f.want(0, "add", "retry downloads")
	f.want(0, "plan")
	f.want(0, "approve", "1")
	f.want(0, "run")
	if j := f.job(1); j.Stage != job.Ready {
		t.Fatalf("job = %+v", j)
	}
	writeFile(t, f.path(1, "plan.md"), planText("changed"))
	r := f.want(0, "publish", "1")
	contains(t, r.stdout, "factory approve 1")
	if j := f.job(1); j.Stage != job.PlanReady || j.CheckedHead != "" || j.ReviewedHead != "" {
		t.Errorf("job = %+v", j)
	}
	if got := created(t); len(got) != 0 {
		t.Errorf("a PR was opened: %q", got)
	}
	contains(t, f.want(0, "status").stdout, "plan-ready", "approve plan")
	f.want(0, "approve", "1")
	if j := f.job(1); j.Stage != job.Approved {
		t.Errorf("job = %+v", j)
	}
}
