package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

const (
	// maxListed is how many files a finding names.
	maxListed = 100
	// maxExcerpt and maxExcerptLine are how many lines of the findings, and
	// how many characters of each, the reason of a stuck job has.
	maxExcerpt     = 10
	maxExcerptLine = 200
)

// verdict is what the check step found. A round passes with the zero verdict.
type verdict struct {
	// findings tell the builder why the round failed.
	findings string
	// protected are the paths that make the job stuck instead.
	protected []string
}

// checkStep merges the base branch into what the builder left and runs the
// checks on the result. It may be repeated at any point: CleanHead is saved
// before anything in the clone is changed, and openClone goes back to it.
func (e *Engine) checkStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	clone, err := e.openClone(ctx, h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	_, approved, err := e.approvedSpec(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: checking, round %d", h.Job.ID, h.Job.Round)
	v, err := e.verify(ctx, h, cfg, clone, approved)
	if err != nil {
		return halt(ctx, h, err)
	}
	switch {
	case len(v.protected) > 0:
		// For the builder, if the owner has it continue.
		if err := e.writeFindings(h.Job, v.findings); err != nil {
			return halt(ctx, h, err)
		}
		h.Job.CleanHead = ""
		return e.stick(h, "the job changed protected paths that the approved spec does not name: "+strings.Join(v.protected, ", "), job.Building)
	case v.findings != "":
		return e.failRound(h, v.findings)
	}
	h.Job.Stage, h.Job.CleanHead = job.Reviewing, ""
	if err := h.Save(); err != nil {
		return err
	}
	e.say("job %d: the checks passed", h.Job.ID)
	return nil
}

// verify does the work of checkStep. An error means there is no verdict. If
// the round passes, the job has the commit that did, not saved yet.
func (e *Engine) verify(ctx context.Context, h *job.Handle, cfg config.Config, clone *gitx.Clone, approved spec.Spec) (verdict, error) {
	j := &h.Job
	failed := func(findings string) (verdict, error) { return verdict{findings: findings}, nil }

	// Left by an attempt that was interrupted after it had failed the round.
	dir := e.Store.RoundDir(j.ID, j.Round)
	if err := removeFile(filepath.Join(dir, findingsFile)); err != nil {
		return verdict{}, err
	}
	forgetResults(j)

	branch, err := clone.Branch(ctx)
	if err != nil {
		return verdict{}, err
	}
	if branch != j.Branch {
		return failed(wrongBranch(branch, j.Branch))
	}
	ahead, err := clone.CommitsAhead(ctx)
	if err != nil {
		return verdict{}, err
	}
	if ahead == 0 {
		return failed(nothingBuilt(j.Branch))
	}
	dirty, err := clone.Dirty(ctx)
	if err != nil {
		return verdict{}, err
	}
	if dirty != "" {
		return failed(uncommitted(dirty))
	}
	if j.Head, err = clone.Head(ctx); err != nil {
		return verdict{}, err
	}
	j.CleanHead = j.Head
	if err := h.Save(); err != nil {
		return verdict{}, err
	}

	if err := e.Owner.Fetch(ctx, cfg.Base); err != nil {
		return verdict{}, err
	}
	base, conflicts, err := clone.SyncBase(ctx, e.Owner, cfg.Base)
	if err != nil {
		return verdict{}, err
	}
	if len(conflicts) > 0 {
		return failed(conflict(cfg.Base, base, conflicts))
	}
	if j.Head, err = clone.Head(ctx); err != nil {
		return verdict{}, err
	}
	if cfg, err = e.configAt(ctx, base, cfg.Base); err != nil {
		return verdict{}, err
	}
	paths, err := clone.ChangedPaths(ctx, base)
	if err != nil {
		return verdict{}, err
	}
	if len(paths) == 0 {
		return failed(nothingBuilt(j.Branch))
	}
	if refused := notNamed(cfg.ProtectedMatches(paths), approved.Protected); len(refused) > 0 {
		return verdict{findings: protectedChanged(refused, base), protected: quoted(refused)}, nil
	}
	// Merging may have changed what is ignored, or run a hook.
	if dirty, err = clone.Dirty(ctx); err != nil {
		return verdict{}, err
	}
	if dirty != "" {
		return failed(uncommitted(dirty))
	}

	outcomes, err := check.Run(ctx, clone.Dir, cfg.Checks, filepath.Join(dir, checksDir), e.path(j.ID, "checks"+pidSuffix), cfg.Limits.StepTimeout)
	if err != nil {
		return verdict{}, err
	}
	if err := allRan(outcomes, cfg.Checks); err != nil {
		return verdict{}, err
	}
	findings, err := e.afterChecks(ctx, j, clone, outcomes)
	if err != nil || findings != "" {
		return verdict{findings: findings}, err
	}
	j.CheckedHead, j.CheckedBase = j.Head, base
	return verdict{}, nil
}

// afterChecks tells what is wrong with the outcomes of the checks, or with
// what they did to the clone. Untracked files they left are removed.
func (e *Engine) afterChecks(ctx context.Context, j *job.Job, clone *gitx.Clone, outcomes []check.Outcome) (string, error) {
	var findings []string
	if slices.ContainsFunc(outcomes, func(o check.Outcome) bool { return !o.Passed() }) {
		findings = append(findings, check.Report(outcomes))
	}
	changes, err := clone.TrackedChanges(ctx)
	if err != nil {
		return "", err
	}
	if changes != "" {
		findings = append(findings, "Running the checks changed tracked files, so they did not check what is committed. "+
			"Commit what they should change, or make them leave it alone.\n\n"+
			lines(strings.Split(changes, "\n"))+"\nThe checks:\n\n"+commands(outcomes))
	}
	branch, err := clone.Branch(ctx)
	if err != nil {
		return "", err
	}
	head := j.Head
	if branch == j.Branch {
		if j.Head, err = clone.Head(ctx); err != nil {
			return "", err
		}
	}
	if branch != j.Branch || head != j.Head {
		findings = append(findings, fmt.Sprintf("Running the checks moved the repository from branch %s at %s to %s at %s. "+
			"A check must not commit, or switch branches.\n\nThe checks:\n\n%s", j.Branch, head, branchName(branch), j.Head, commands(outcomes)))
	}
	if err := clone.CleanUntracked(ctx); err != nil {
		return "", err
	}
	return strings.Join(findings, "\n"), nil
}

// allRan makes sure that the outcomes are those of the configured checks.
func allRan(outcomes []check.Outcome, checks []string) error {
	ran := make([]string, len(outcomes))
	for i, o := range outcomes {
		ran[i] = o.Command
	}
	if len(checks) == 0 || !slices.Equal(ran, checks) {
		return fmt.Errorf("the checks that ran are %q, but the configured ones are %q", ran, checks)
	}
	return nil
}

// failRound ends a round that has findings: the builder gets them in the next
// round, or the job is stuck if there is none left.
func (e *Engine) failRound(h *job.Handle, findings string) error {
	j := &h.Job
	// Before the stage, so that a crash cannot lose them.
	if err := e.writeFindings(*j, findings); err != nil {
		return fmt.Errorf("job %d: %w", j.ID, err)
	}
	j.CleanHead = ""
	forgetResults(j)
	if j.RoundsLeft <= 0 {
		return e.stick(h, fmt.Sprintf("all rounds are used up. The last findings are in %s and begin:\n\n%s",
			e.findingsPath(*j), excerpt(findings)), job.Building)
	}
	round := j.Round
	j.Stage, j.Round, j.RoundsLeft = job.Building, j.Round+1, j.RoundsLeft-1
	if err := h.Save(); err != nil {
		return err
	}
	e.say("job %d: round %d has findings, rounds left: %d", j.ID, round, j.RoundsLeft+1)
	return nil
}

func (e *Engine) findingsPath(j job.Job) string {
	return filepath.Join(e.Store.RoundDir(j.ID, j.Round), findingsFile)
}

func (e *Engine) writeFindings(j job.Job, findings string) error {
	path := e.findingsPath(j)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, findings)
}

// checkedCurrent tells whether head is the commit that passed the checks. Any
// other commit needs them again.
func checkedCurrent(h *job.Handle, head string) bool {
	return head != "" && h.Job.CheckedHead == head
}

// notNamed returns the paths that the spec does not name as ones to change.
func notNamed(paths []string, named []spec.ProtectedPath) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		path = strings.ToLower(path)
		return slices.ContainsFunc(named, func(p spec.ProtectedPath) bool {
			entry := strings.ToLower(p.Path)
			return path == entry || strings.HasSuffix(entry, "/") && strings.HasPrefix(path, entry)
		})
	})
}

// The findings of the check step follow, for a builder to act on.

func wrongBranch(branch, want string) string {
	return fmt.Sprintf("The work must be on branch %s, but the repository is on %s. Check out %s, bring the work there "+
		"if you committed it elsewhere, and leave that branch checked out.\n", want, branchName(branch), want)
}

func branchName(branch string) string {
	if branch == "" {
		return "no branch (detached HEAD)"
	}
	return "branch " + branch
}

func nothingBuilt(branch string) string {
	return fmt.Sprintf("Branch %s has no changes compared to the base branch. Do the work and commit it on this branch.\n", branch)
}

func uncommitted(dirty string) string {
	return "The working tree is not clean. Commit or delete each of these, listed as by `git status --porcelain`. " +
		"A file marked assume-unchanged or skip-worktree must have that mark removed.\n\n" + lines(strings.Split(dirty, "\n"))
}

func conflict(branch, commit string, paths []string) string {
	return fmt.Sprintf("The base branch %s, now at %s, cannot be merged into your branch without conflicts. The merge was undone. "+
		"Run `git merge refs/factory/base`, resolve the conflicts and commit the merge.\n\nFiles with conflicts:\n\n%s",
		branch, commit, lines(quoted(paths)))
}

func protectedChanged(paths []string, base string) string {
	return fmt.Sprintf("These protected paths were changed although the spec did not name them. Unless the current spec names one, "+
		"undo its change and commit that, for example with `git checkout %s -- <path>`, or `git rm` if it is new.\n\n%s",
		base, lines(quoted(paths)))
}

// commands lists the checks that ran.
func commands(outcomes []check.Outcome) string {
	list := make([]string, len(outcomes))
	for i, o := range outcomes {
		list[i] = o.Command
	}
	return lines(quoted(list))
}

// quoted quotes what would not be readable as one line.
func quoted(list []string) []string {
	out := slices.Clone(list)
	for i, s := range out {
		if strconv.Quote(s) != `"`+s+`"` {
			out[i] = strconv.Quote(s)
		}
	}
	return out
}

// lines is an indented list, of maxListed items at most.
func lines(list []string) string {
	var b strings.Builder
	for i, item := range list {
		if i == maxListed {
			fmt.Fprintf(&b, "    ... and %d more\n", len(list)-i)
			break
		}
		fmt.Fprintf(&b, "    %s\n", item)
	}
	return b.String()
}

// excerpt returns the first lines of the findings.
func excerpt(findings string) string {
	var kept []string
	for line := range strings.Lines(findings) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(kept) == maxExcerpt {
			kept = append(kept, "...")
			break
		}
		kept = append(kept, cut(strings.TrimRight(line, "\r\n"), maxExcerptLine))
	}
	return strings.Join(kept, "\n")
}
