package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// A config from before there were languages stops every command that reads
// it, and no job moves.
func TestConfigWithoutLanguage(t *testing.T) {
	for name, setup := range map[string]func(f *fixture) (drop func() (named string)){
		"repo": func(f *fixture) func() string {
			return func() string {
				f.upstream(".factory.yml", strings.Replace(testConfig, "language: go\n", "", 1))
				return ".factory.yml on origin/main"
			}
		},
		"local": func(f *fixture) func() string {
			path := filepath.Join(f.local(localConfig), "factory.yml")
			return func() string {
				writeFile(f.t, path, strings.Replace(localConfig, "language: go\n", "", 1))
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
				if err == nil || strings.Count(err.Error(), named) != 1 || !strings.Contains(line, named+": language is missing: add language: go or language: javascript") {
					t.Errorf("%s: err = %q, want one line naming %s once, and the fix", what, err, named)
				}
			}
			if one, two := f.job(1), f.job(2); one.Stage != job.Approved || two.Stage != job.SpecReady {
				t.Errorf("jobs = %+v, %+v", one, two)
			}
			if n := len(fakebin.Calls(t)); n != 0 {
				t.Errorf("%d calls of bob", n)
			}
		})
	}
}

// The language picks the built-in reviewers that review a job and that the
// proof before publishing expects, and a repo file still replaces one.
func TestJavaScriptReviewers(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "language: go", "language: javascript")
	f.upstream(".factory/reviewers/spec.md", "Check the spelling.\n")
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.run()
	f.published(1)

	calls := callsTo(t, "reviewer concurrency")
	if len(calls) != 1 {
		t.Fatalf("%d calls of the concurrency reviewer", len(calls))
	}
	contains(t, calls[0].Prompt, "unhandled promise rejections", "AbortSignal", "event loop")
	if strings.Contains(calls[0].Prompt, "goroutine") {
		t.Error("the concurrency reviewer was told about goroutines")
	}
	if calls := callsTo(t, "reviewer security"); len(calls) != 1 || !strings.Contains(calls[0].Prompt, "prototype pollution") {
		t.Errorf("security calls = %+v", calls)
	}
	if calls := callsTo(t, "reviewer spec"); len(calls) != 1 || !strings.Contains(calls[0].Prompt, "Check the spelling.") || strings.Contains(calls[0].Prompt, "acceptance criterion") {
		t.Errorf("spec calls = %+v", calls)
	}
}
