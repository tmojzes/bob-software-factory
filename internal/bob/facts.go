// Package bob holds what is known about how Bob Shell (`bob run`) behaves.
package bob

import (
	"sync"
	"testing"
)

// Facts are the Bob 2.1.0 behaviours the rest of the program depends on.
// docs/bob-probe.md has the evidence for each one.
type Facts struct {
	// ResumeWorks: `--resume <task-id>` from a separate process continues the task.
	ResumeWorks bool
	// CostCumulativeOnResume: session_costs of a resumed task includes the earlier runs.
	CostCumulativeOnResume bool
	// MaxCostCumulativeOnResume: --max-cost is compared with that cumulative cost.
	// Established from Bob's code, not observed. The comparison is not a hard
	// cap either: Bob makes it only when a task would take another turn, so a
	// task can overspend by one turn.
	MaxCostCumulativeOnResume bool
	// CostReadable: the final result event carries stats.session_costs.
	CostReadable bool
}

var (
	mu    sync.RWMutex
	facts = Facts{
		ResumeWorks:               true,
		CostCumulativeOnResume:    true,
		MaxCostCumulativeOnResume: true,
		CostReadable:              true,
	}
)

// CurrentFacts returns the facts in force.
func CurrentFacts() Facts {
	mu.RLock()
	defer mu.RUnlock()
	return facts
}

// SetFactsForTest replaces the facts for one test and restores the previous
// ones when the test ends. The facts are the same for the whole process, so
// it is not for tests that call t.Parallel.
func SetFactsForTest(t testing.TB, f Facts) {
	t.Helper()
	mu.Lock()
	prev := facts
	facts = f
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		facts = prev
		mu.Unlock()
	})
}

// unavailablePatterns are substrings of Bob's output or errors that mean Bob
// cannot be used right now (no key, key rejected, no credit, or no network),
// as opposed to a task that failed. Matching is case sensitive. The Bob
// messages go through Bob's translation function, so they are the English
// wording and may differ under another locale.
var unavailablePatterns = []string{
	// Probe 6, stderr when BOB_API_KEY is unset.
	"Bob API key is required",
	// From Bob's code: HTTP 401 with an API key.
	"Invalid or expired API key",
	// From Bob's code: HTTP 402 (no credit left, trial over, plan suspended).
	"Budget Exceeded",
	"gone over your budget allowance",
	"Your Free trial has expired",
	"put all the trial Bobcoins to good use",
	"Plan suspended",
	"Team Budget Exceeded",
	// Network errors.
	"ENOTFOUND",
	"ECONNREFUSED",
	"ECONNRESET",
	"EAI_AGAIN",
	"ETIMEDOUT",
}
