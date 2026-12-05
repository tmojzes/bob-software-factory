package engine

import (
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// digestText is what the tester says about a failed check, in plain language.
const digestText = "The check failed because the retry loop never runs. Start with work.txt:1.\n"

func TestTesterRunsOnFailure(t *testing.T) {
	t.Run("a failed check is digested for the builder", func(t *testing.T) {
		f := newFixture(t)
		f.checks(`"echo broken; exit 1"`)
		f.rules(
			rule{Match: "ROLE: builder", Responses: []answer{{Sh: work}}},
			rule{Match: "ROLE: tester", Responses: []answer{{Final: digestText}}},
		)
		h := f.building(specText("T"))
		f.steps(h, job.Checking, job.Building)

		asked := callsTo(t, "tester")
		if len(asked) != 1 {
			t.Fatalf("%d tester calls, want 1", len(asked))
		}
		c := asked[0]
		if c.Agent != runtime.Tester || c.Model != "reviewer-model" || !c.ReadOnly {
			t.Errorf("request = %+v", c)
		}
		if want := f.path(1, "rounds/1/tester.jsonl"); c.TranscriptPath != want {
			t.Errorf("transcript = %q, want %q", c.TranscriptPath, want)
		}
		if !exists(c.TranscriptPath) {
			t.Error("the tester has no transcript")
		}
		contains(t, c.Prompt, "echo broken; exit 1", "broken")
		if got := readFile(t, f.path(1, "rounds/1/check-digest.md")); got != digestText {
			t.Errorf("check-digest.md = %q", got)
		}

		// The digest reaches the builder alongside the findings.
		f.steps(h, job.Checking)
		builders := callsTo(t, "builder")
		if len(builders) != 2 {
			t.Fatalf("%d builder calls, want 2", len(builders))
		}
		contains(t, builders[1].Prompt, digestText, "echo broken; exit 1")
	})

	t.Run("passing checks ask no tester", func(t *testing.T) {
		f := newFixture(t)
		f.builder(answer{Sh: work})
		h := f.building(specText("T"))
		f.steps(h, job.Checking, job.Reviewing)
		if asked := callsTo(t, "tester"); len(asked) != 0 {
			t.Errorf("tester was asked: %+v", asked)
		}
		if exists(f.path(1, "rounds/1/check-digest.md")) {
			t.Error("a digest was made although the checks passed")
		}
	})
}
