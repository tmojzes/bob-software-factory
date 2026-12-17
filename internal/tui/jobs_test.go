package tui

import (
	"strconv"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// TestJobsView renders the jobs of a fixture store, without an engine: the
// view shows each job's ID, feature, stage and token total, and the marker of
// what the owner has to do, worded as the status command words it.
func TestJobsView(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		feature string
		stage   job.Stage
		cost    int64
		needs   string
	}{
		{"queue a queue", job.Queued, 2100, ""},
		{"work on it", job.Working, 3200, ""},
		{"ready for the owner", job.Ready, 4300, "open the PR (yours)"},
		{"open for review", job.PROpen, 5400, "review PR"},
		{"stuck on a check", job.Stuck, 6500, "read stuck.md"},
	}
	for i, f := range fixtures {
		j, err := store.Add(f.feature)
		if err != nil {
			t.Fatal(err)
		}
		h, err := store.Acquire(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Job.Stage, h.Job.Cost = f.stage, f.cost
		if err := h.Save(); err != nil {
			h.Release()
			t.Fatal(err)
		}
		h.Release()
		if j.ID != i+1 {
			t.Fatalf("job %d got ID %d", i, j.ID)
		}
	}

	view := newJobs(store).View()
	for _, want := range []string{"ID", "FEATURE", "STAGE", "TOKENS", "NEEDS YOU"} {
		if !strings.Contains(view, want) {
			t.Errorf("the header has no %q:\n%s", want, view)
		}
	}
	for _, f := range fixtures {
		line, ok := rowOf(view, f.feature)
		if !ok {
			t.Errorf("no row for %q:\n%s", f.feature, view)
			continue
		}
		for _, want := range []string{strconv.FormatInt(f.cost, 10), string(f.stage)} {
			if !strings.Contains(line, want) {
				t.Errorf("the row of %q has no %q: %q", f.feature, want, line)
			}
		}
		if f.needs != "" && !strings.Contains(line, f.needs) {
			t.Errorf("the row of %q has no %q: %q", f.feature, f.needs, line)
		}
	}
	// The IDs are the store's: the first job is 1 and the last 5. The marker
	// of the selected row comes before the IDs.
	for id := range fixtures {
		line := mustRow(t, view, fixtures[id].feature)
		rest := strings.TrimLeft(line, "> ")
		if !strings.HasPrefix(rest, strconv.Itoa(id+1)+" ") {
			t.Errorf("the row of %q does not start with ID %d: %q", fixtures[id].feature, id+1, line)
		}
	}
}

// rowOf is the line of the table that is about a feature.
func rowOf(view, feature string) (string, bool) {
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, feature) {
			return line, true
		}
	}
	return "", false
}

func mustRow(t *testing.T, view, feature string) string {
	t.Helper()
	line, ok := rowOf(view, feature)
	if !ok {
		t.Fatalf("no row for %q:\n%s", feature, view)
	}
	return line
}

// A queued job that waits for another to be merged says so, as `factory
// status` does, and one that can never go on needs the owner.
func TestJobsViewShowsTheWait(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, feature := range []string{"first", "gone"} {
		if _, err := store.Add(feature); err != nil {
			t.Fatal(err)
		}
	}
	h, err := store.Acquire(2)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage = job.Dropped
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	h.Release()
	for feature, after := range map[string]int{"waits": 1, "never": 2} {
		if _, err := store.AddAfter(feature, after); err != nil {
			t.Fatal(err)
		}
	}
	view := newJobs(store).View()
	for feature, want := range map[string]string{
		"waits": "queued (after job 1)",
		"never": "job 2 was dropped: drop this one, or add it again",
	} {
		if line := mustRow(t, view, feature); !strings.Contains(line, want) {
			t.Errorf("the row of %q has no %q: %q", feature, want, line)
		}
	}
}
