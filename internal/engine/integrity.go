package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
)

// integrityPhase has the manager check the work that the gates of the pass
// ran on for ways around them. A pass whose gates did not run has nothing to
// check, and is over. A verdict is of the one commit that it judged: if the
// job is verified again in the same pass and gets another, the manager is
// asked about that one. Only work that the verify passed, and that the check
// finds clean, goes on to the reviewers. Anything else is open work for the
// next pass.
func (e *Engine) integrityPhase(ctx context.Context, h *job.Handle, cfg config.Config) error {
	j := &h.Job
	planMD, approved, err := e.approvedPlan(*j)
	if err != nil {
		return halt(ctx, h, err)
	}
	outcomes, err := e.outcomes(*j)
	if errors.Is(err, fs.ErrNotExist) {
		return e.toNextPass(ctx, h)
	}
	if err != nil {
		return halt(ctx, h, err)
	}
	// Without a decision on this commit, the manager is asked; the prompt takes
	// git commands.
	raw, ok, err := decide.LastAt(e.path(j.ID, decisionsFile), j.Pass, kindIntegrity, j.Head)
	if err != nil {
		return halt(ctx, h, err)
	}
	if !ok {
		e.say("job %d: pass %d, the integrity check", j.ID, j.Pass)
		text, dir, err := e.integrityPrompt(ctx, h, cfg, planMD, approved, outcomes)
		if err != nil {
			return e.giveUpAt(ctx, h, err, at(job.PhaseIntegrity))
		}
		raw, err = e.decide(ctx, h, cfg, kindIntegrity, j.Head, dir, func() string { return text }, func(final string) (any, error) {
			return decide.ParseIntegrity(final)
		})
		if err != nil {
			return e.giveUpAt(ctx, h, err, at(job.PhaseIntegrity))
		}
	}
	var verdict decide.Integrity
	if err := json.Unmarshal(raw, &verdict); err != nil {
		return halt(ctx, h, fmt.Errorf("the decision log has an integrity decision of pass %d that cannot be read: %w", j.Pass, err))
	}
	// Before the phase, so that a crash cannot lose them.
	if err := e.writeIntegrity(*j, verdict.Findings); err != nil {
		return halt(ctx, h, err)
	}
	switch {
	case len(verdict.Findings) > 0:
		e.say("job %d: pass %d, the integrity check found %d %s", j.ID, j.Pass, len(verdict.Findings), plural(len(verdict.Findings), "problem"))
		return e.toNextPass(ctx, h)
	case j.CheckedHead == "":
		// A gate that must pass is red, or the verify found something else.
		return e.toNextPass(ctx, h)
	}
	return e.toPhase(ctx, h, job.PhaseReview)
}

// integrityPrompt is the prompt of the integrity check, and the directory to
// run it in: the verify directory, made a fresh checkout of the job's head.
// That is taken from the task repository, which only the program writes.
func (e *Engine) integrityPrompt(ctx context.Context, h *job.Handle, cfg config.Config, planMD string, approved plan.Plan, outcomes []check.Outcome) (text, dir string, err error) {
	task, err := e.openTask(ctx, h, cfg)
	if err != nil {
		return "", "", err
	}
	j := h.Job
	repo, err := e.checkoutAt(ctx, j, task, j.Head)
	if err != nil {
		return "", "", err
	}
	// The gates ran on the merge with the base that they were held to.
	changed, err := repo.ChangedPaths(ctx, j.GatesBase)
	if err != nil {
		return "", "", err
	}
	diff, err := repo.Diff(ctx, j.GatesBase)
	if err != nil {
		return "", "", err
	}
	aside := NotThisTask(approved)
	notThis, err := e.leftRed(ctx, j, cfg.Base, changed, outcomes, aside)
	if err != nil {
		return "", "", err
	}
	return prompt.ManagerIntegrity(prompt.IntegrityInput{
		Diff:        diff,
		GateReport:  check.ReportAside(outcomes, aside),
		NotThisTask: notThis,
		Plan:        planMD,
		Changed:     changed,
	}), repo.Dir, nil
}

// writeIntegrity writes what the integrity check of the job's pass found to
// integrity.md, which is not there if it found nothing.
func (e *Engine) writeIntegrity(j job.Job, findings []decide.Finding) error {
	path := filepath.Join(e.Store.PassDir(j.ID, j.Pass), integrityFile)
	if len(findings) == 0 {
		return removeFile(path)
	}
	var b strings.Builder
	b.WriteString("# What the integrity check found\n\n")
	for _, f := range findings {
		if f.File != "" {
			fmt.Fprintf(&b, "- %s: %s\n", oneLine(f.File), oneLine(f.Problem))
		} else {
			fmt.Fprintf(&b, "- %s\n", oneLine(f.Problem))
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, b.String())
}

// leftRed is what the integrity check is shown of the gates in aside: see
// notThisTaskReport. It is "" when there are none. Their output at the base
// is that of the gates of the config the job was checked with, on the commit
// of branch that its gates were held to. If it cannot be had, the check is
// told so, and goes on.
func (e *Engine) leftRed(ctx context.Context, j job.Job, branch string, changed []string, outcomes []check.Outcome, aside map[string]bool) (string, error) {
	if len(aside) == 0 {
		return "", nil
	}
	var known *baseRun
	pinned, err := e.pinned(ctx, j.GatesBase, branch)
	var run baseRun
	if err == nil {
		run, err = e.baseGates(ctx, pinned.cfg, j.GatesBase)
	}
	switch {
	case err == nil:
		known = &run
	case ctx.Err() != nil:
		return "", err
	default:
		e.say("job %d: the integrity check does not get the gates' output at the base: %v", j.ID, err)
	}
	return notThisTaskReport(known, outcomes, aside, changed), nil
}

// notThisTaskReport tells what each gate in keep printed on the base and
// what it prints now, as the end of its output, and which files the job
// changed. The manager sets the two against each other: a failure that is new,
// in a changed file, is the job's. base is nil if the output at the base is
// not available. It is "" when keep has no gate of now.
func notThisTaskReport(base *baseRun, now []check.Outcome, keep map[string]bool, changed []string) string {
	var b strings.Builder
	for _, o := range now {
		if !keep[o.Command] {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("Files the job changed:\n")
			for _, path := range changed[:min(len(changed), maxChanged)] {
				fmt.Fprintf(&b, "- %s\n", oneLine(path))
			}
			if len(changed) > maxChanged {
				fmt.Fprintf(&b, "- and %d more\n", len(changed)-maxChanged)
			}
		}
		fmt.Fprintf(&b, "\n### %s\n\n", codeSpan(oneLine(o.Command)))
		was := -1
		if base != nil {
			was = slices.IndexFunc(base.Outcomes, func(w check.Outcome) bool { return w.Command == o.Command })
		}
		switch {
		case base == nil:
			b.WriteString("The output at the base is not available.\n\n")
		case was < 0:
			b.WriteString("At the base: the gate did not run there.\n\n")
		default:
			writeOutput(&b, "At the base:", base.Outcomes[was])
		}
		writeOutput(&b, "Now:", o)
	}
	return b.String()
}

// writeOutput says how a gate ended, and gives the end of its output.
func writeOutput(b *strings.Builder, label string, o check.Outcome) {
	how := fmt.Sprintf("failed, exit %d", o.ExitCode)
	switch {
	case o.Passed():
		how = "passed"
	case o.TimedOut:
		how = "timed out"
	case o.ExitCode < 0:
		how = "killed by a signal"
	}
	fmt.Fprintf(b, "%s %s.\n", label, how)
	text, cut, err := check.Tail(o)
	switch {
	case err != nil:
		b.WriteString("Its output cannot be read.\n")
	case text == "":
		b.WriteString("It wrote no output.\n")
	default:
		if cut {
			b.WriteString("The end of its output:\n")
		}
		fence := strings.Repeat("`", max(3, longestBackticks(text)+1))
		fmt.Fprintf(b, "%s\n%s\n%s\n", fence, text, fence)
	}
	b.WriteString("\n")
}
