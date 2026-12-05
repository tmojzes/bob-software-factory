package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

func TestUnlimitedCostNeverRunsOut(t *testing.T) {
	limits := config.Limits{Rounds: 2, StepTimeout: time.Minute, StepTokens: config.Unlimited, StepTurns: 200, JobTokens: config.Unlimited}
	// A job that has spent a lot already, approved under unlimited.
	j := job.Job{Stage: job.Building, Cost: 5000}
	renew(&j, limits)
	for _, share := range []int{1, 3} {
		r, err := withinLimits(j, runtime.Request{}, limits, share)
		if err != nil {
			t.Fatalf("share %d: %v", share, err)
		}
		if r.MaxTokens < config.Unlimited/10 || r.MaxTokens > config.Unlimited || r.MaxTurns != 200 {
			t.Errorf("share %d: request = %+v", share, r)
		}
	}
	// The spec step, before any approval, uses job-tokens as its budget.
	spec := job.Job{Stage: job.Specing}
	if r, err := withinLimits(spec, runtime.Request{}, limits, 1); err != nil || r.MaxTokens < config.Unlimited/10 {
		t.Errorf("spec step: request = %+v, err = %v", r, err)
	}
	// A finite step token limit still caps each call under an unlimited job
	// budget.
	limits.StepTokens = 5
	if r, err := withinLimits(j, runtime.Request{}, limits, 1); err != nil || r.MaxTokens != 5 {
		t.Errorf("finite step tokens: request = %+v, err = %v", r, err)
	}
	// And a finite job budget still runs out.
	limits.JobTokens = 1
	renew(&j, limits)
	j.Cost += 1
	if _, err := withinLimits(j, runtime.Request{}, limits, 1); !errors.Is(err, errBudget) {
		t.Errorf("finite job tokens: err = %v, want errBudget", err)
	}
}
