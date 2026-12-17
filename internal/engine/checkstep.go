package engine

import (
	"context"
	"errors"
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
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

const (
	// maxListed is how many files a finding names.
	maxListed = 100
	// maxExcerpt and maxExcerptLine are how many lines of the findings, and
	// how many characters of each, the reason of a stuck job has.
	maxExcerpt     = 10
	maxExcerptLine = 200
)

// verdict is what the verify found. The pass's work passes if it has neither
// findings nor protected paths.
type verdict struct {
	// findings tell the manager what is wrong with the work.
	findings string
	// protected are the paths that make the job stuck instead.
	protected []string
	// stuck is why the job is stuck where it is, if it is.
	stuck string
	// replan is why the plan goes back to the owner, if it does.
	replan string
}

// verifyPhase merges the base branch into the task head and runs the gates
// on the result, in a repository of the program's own. The task branch moves
// on to that merge. It may be repeated at any point, since it starts from
// nothing.
func (e *Engine) verifyPhase(ctx context.Context, h *job.Handle, cfg config.Config) error {
	// The gates of an interrupted verify may still run.
	if err := e.killLeftovers(h.Job.ID); err != nil {
		return halt(ctx, h, err)
	}
	planMD, _, err := e.approvedPlan(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	task, err := e.openTask(ctx, h, cfg)
	if err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseVerify))
	}
	forgetResults(&h.Job)
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: pass %d, verify", h.Job.ID, h.Job.Pass)
	v, err := e.verify(ctx, h, cfg, task, planMD)
	if err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseVerify))
	}
	return e.conclude(ctx, h, v)
}

// conclude moves the job on to where the verdict sends it.
func (e *Engine) conclude(ctx context.Context, h *job.Handle, v verdict) error {
	switch {
	case v.replan != "":
		return e.toPlanReady(h, v.replan)
	case v.stuck != "":
		return e.stick(h, v.stuck, at(job.PhaseVerify))
	case len(v.protected) > 0:
		// For the manager, if the owner has it go on.
		if err := e.writeFindings(h.Job, v.findings); err != nil {
			return halt(ctx, h, err)
		}
		return e.stick(h, "the job changed protected paths that the approved plan does not name: "+strings.Join(v.protected, ", "), at(job.PhaseNext))
	case v.findings != "":
		// Before the phase, so that a crash cannot lose them.
		if err := e.writeFindings(h.Job, v.findings); err != nil {
			return halt(ctx, h, err)
		}
		e.say("job %d: pass %d has findings", h.Job.ID, h.Job.Pass)
	default:
		e.say("job %d: the gates passed", h.Job.ID)
	}
	return e.toPhase(ctx, h, job.PhaseIntegrity)
}

// verify does the work of verifyPhase, for the plan that was approved,
// planMD. An error means there is no verdict. If the work passes, the job has
// the commit that did, not saved yet.
func (e *Engine) verify(ctx context.Context, h *job.Handle, cfg config.Config, task *gitx.Checkout, planMD string) (verdict, error) {
	j := &h.Job
	failed := func(findings string) (verdict, error) { return verdict{findings: findings}, nil }

	// Left by an attempt that was interrupted after it had found something.
	if err := removeFile(e.findingsPath(*j)); err != nil {
		return verdict{}, err
	}
	if err := gitx.RemoveTree(e.gatesPath(*j)); err != nil {
		return verdict{}, err
	}

	if err := e.Owner.Fetch(ctx, cfg.Base); err != nil {
		return verdict{}, err
	}
	pushed, foreign, err := e.atOrigin(ctx, h)
	if err != nil {
		return verdict{}, err
	}
	repo, base, err := e.freshCheckout(ctx, *j, cfg.Base, pushed, foreign)
	if err != nil {
		return verdict{}, err
	}
	pinned, err := e.pinned(ctx, base, cfg.Base)
	if err != nil {
		return verdict{}, err
	}
	approved, replan, err := e.holdToBase(ctx, h, pinned.cfg, base, planMD)
	if err != nil || replan != "" {
		return verdict{replan: replan}, err
	}
	if err := e.taskTip(ctx, h, task); err != nil {
		return verdict{}, err
	}
	if err := repo.FetchFrom(ctx, task, j.TaskHead); err != nil {
		return verdict{}, err
	}
	j.Head = j.TaskHead
	ahead, err := repo.Ahead(ctx, base, j.Head)
	if err != nil {
		return verdict{}, err
	}
	if ahead == 0 {
		return failed(nothingBuilt(j.Branch))
	}

	into := sources(pushed, foreign, j.Branch, cfg.Base, base)
	findings, err := mergeAll(ctx, repo, *j, into)
	if err != nil || findings != "" {
		return verdict{findings: findings}, err
	}
	if j.Head, err = repo.Head(ctx); err != nil {
		return verdict{}, err
	}
	if err := e.advanceTask(ctx, h, task, repo); err != nil {
		return verdict{}, err
	}
	return e.inspect(ctx, h, repo, into, base, pinned, approved)
}

// taskTip makes the job's task head where the task branch is. That is a
// commit that has the task head, if a run was stopped after it had moved the
// branch on, and before it had saved that. Anything else is an error.
func (e *Engine) taskTip(ctx context.Context, h *job.Handle, task *gitx.Checkout) error {
	j := &h.Job
	tip, err := (&gitx.Clone{Dir: task.Dir}).Tip(ctx, j.Branch)
	if err != nil || tip == j.TaskHead {
		return err
	}
	lost := 1
	if tip != "" {
		if lost, err = task.Ahead(ctx, tip, j.TaskHead); err != nil {
			return err
		}
	}
	if lost > 0 {
		return fmt.Errorf("the task branch %s is at %q, which does not have the job's work at %s", j.Branch, tip, j.TaskHead)
	}
	j.TaskHead = tip
	return nil
}

// advanceTask moves the task branch on to the job's head, which has the base
// branch and what others pushed merged in, so that the workers of the next
// pass start from it. It is taken from the verify directory before anything
// ran there.
func (e *Engine) advanceTask(ctx context.Context, h *job.Handle, task, repo *gitx.Checkout) error {
	j := &h.Job
	if j.Head == j.TaskHead {
		return nil
	}
	if err := task.FetchFrom(ctx, repo, j.Head); err != nil {
		return err
	}
	if err := task.Advance(ctx, j.Branch, j.Head); err != nil {
		return err
	}
	j.TaskHead = j.Head
	return h.Save()
}

// holdToBase brings the approved plan, planMD, up to the gates on base, the
// commit that the job is verified with. A gate that has turned green there
// must pass from now on, and the plan with it is the approved one. If that is
// a gate more than before, passes without progress count from now on: what was
// left to do without it is no best to hold the job to. Only the base and the
// config can add one, and not the commits of the job. A worker that writes to
// the local config outside its clone could still add one. replan is why the
// plan goes back to the owner instead: a gate has no choice, or the owner has
// edited plan.md since it was read as planMD.
func (e *Engine) holdToBase(ctx context.Context, h *job.Handle, cfg config.Config, base, planMD string) (approved plan.Plan, replan string, err error) {
	was := h.Job
	defer func() {
		if err != nil {
			// Whoever saves the job next must not save half of this.
			h.Job = was
		}
	}()
	md, changed, unassigned, err := e.reconcileBase(ctx, h, cfg, base, planMD)
	if errors.Is(err, errPlanChanged) {
		return plan.Plan{}, errPlanChanged.Error(), nil
	}
	if err != nil {
		return plan.Plan{}, "", err
	}
	if len(unassigned) > 0 {
		if changed {
			if err := writeAtomic(e.path(h.Job.ID, planFile), md); err != nil {
				return plan.Plan{}, "", err
			}
		}
		// The caller saves the job, as it sends it to the owner.
		return plan.Plan{}, fmt.Sprintf("the gates on the base branch at %.12s changed, and %s %s no choice in %s",
			base, strings.Join(codeSpans(unassigned), ", "), has(len(unassigned)), e.path(h.Job.ID, planFile)), nil
	}
	if approved, err = plan.Parse(md); err != nil {
		return plan.Plan{}, "", err
	}
	if !changed {
		if h.Job.GatesBase != was.GatesBase {
			err = h.Save()
		}
		return approved, "", err
	}
	before, err := plan.Parse(planMD)
	if err != nil {
		return plan.Plan{}, "", err
	}
	if mustPassMore(before, approved) {
		h.Job.Progress, h.Job.Unknown = nil, 0
	}
	// All in one save, so that a crash leaves all of it or nothing.
	return approved, "", e.saveWithPlan(h, md)
}

// mustPassMore tells whether the plan after has a gate that must pass, and
// that need not, or was not there, in the plan before.
func mustPassMore(before, after plan.Plan) bool {
	was := mustPass(before)
	for command, must := range mustPass(after) {
		if must && !was[command] {
			return true
		}
	}
	return false
}

// codeSpans puts each command in backticks.
func codeSpans(commands []string) []string {
	out := make([]string, len(commands))
	for i, c := range commands {
		out[i] = "`" + c + "`"
	}
	return out
}

// has is "has" for one, and "have" for more.
func has(n int) string {
	if n == 1 {
		return "has"
	}
	return "have"
}

// mustPass tells, by command, whether each gate of the plan must pass. Only a
// gate that is red at the base and not this task, with a reason, need not:
// any other must, also one without a choice.
func mustPass(p plan.Plan) map[string]bool {
	must := make(map[string]bool, len(p.Gates))
	for _, g := range p.Gates {
		aside := g.RedAtBase && !g.MustPass && g.Reason != ""
		must[g.Command] = !aside
	}
	return must
}

// NotThisTask are the gates that the plan p lets the job leave failing, by
// command: see mustPass. A gate that p does not have must pass.
func NotThisTask(p plan.Plan) map[string]bool { return notThisTask(mustPass(p)) }

// notThisTask are the gates that the plan lets the job leave failing, by
// command. A gate that the plan does not have must pass.
func notThisTask(must map[string]bool) map[string]bool {
	aside := map[string]bool{}
	for command, pass := range must {
		if !pass {
			aside[command] = true
		}
	}
	return aside
}

// required are the outcomes of the gates that must pass.
func required(outcomes []check.Outcome, aside map[string]bool) []check.Outcome {
	return slices.DeleteFunc(slices.Clone(outcomes), func(o check.Outcome) bool { return aside[o.Command] })
}

// anyFailed tells whether one of the outcomes failed.
func anyFailed(outcomes []check.Outcome) bool {
	return slices.ContainsFunc(outcomes, func(o check.Outcome) bool { return !o.Passed() })
}

// atOrigin asks origin what is on the job's branch. pushed is the last commit
// of the job that is known to be there, or "", and foreign one that someone
// else has pushed there since, or "". Later commits have to descend from both,
// since nothing is forced. A push whose end is not known is settled here. What
// did not arrive is not built on: it may have been refused.
//
// Origin is asked also for a job that has pushed nothing, since its branch may
// be there all the same, and a push could not be made over it.
func (e *Engine) atOrigin(ctx context.Context, h *job.Handle) (pushed, foreign string, err error) {
	j := &h.Job
	at, err := e.Owner.RemoteHead(ctx, j.Branch)
	if err != nil {
		return "", "", fmt.Errorf("origin cannot be reached: %w", err)
	}
	if at != "" && at == j.PushingHead {
		if err := e.arrived(ctx, h, at); err != nil {
			return "", "", err
		}
	}
	if at == "" || at == j.PushedHead {
		return j.PushedHead, "", nil
	}
	// Kept in the owner's repository, which no worker can reach.
	if foreign, err = e.Owner.FetchBranch(ctx, j.Branch); err != nil {
		return "", "", fmt.Errorf("origin cannot be reached: %w", err)
	}
	e.say("job %d: someone else has pushed %s to its branch at origin, which is merged in", j.ID, foreign)
	return j.PushedHead, foreign, nil
}

// freshCheckout makes the repository to verify the job in, with the owner's
// origin/<branch>, which is the commit base, what was pushed of the job, and
// what others pushed to its branch.
func (e *Engine) freshCheckout(ctx context.Context, j job.Job, branch, pushed, foreign string) (repo *gitx.Checkout, base string, err error) {
	dir := e.path(j.ID, verifyDir)
	if err := gitx.RemoveTree(dir); err != nil {
		return nil, "", err
	}
	if repo, err = e.Owner.NewCheckout(ctx, dir); err != nil {
		return nil, "", err
	}
	if base, err = repo.FetchBase(ctx, e.Owner, branch); err != nil {
		return nil, "", err
	}
	if pushed != "" {
		if err := repo.FetchPushed(ctx, e.Owner, pushed); err != nil {
			return nil, "", err
		}
	}
	if foreign != "" {
		err = repo.FetchOrigin(ctx, e.Owner, foreign)
	}
	return repo, base, err
}

// A source is what a job's commit is merged with.
type source struct {
	commit string
	// what says what it is, and message is for the merge commit.
	what, message string
	// ref is what it is called in the checkout.
	ref string
}

// baseRef is what the base branch is called in the checkout.
const baseRef = "refs/factory/base"

// sources are what was pushed of the job before, what others pushed to its
// branch at origin, and the base branch, whose commit is base.
func sources(pushed, foreign, branch, baseBranch, base string) []source {
	var into []source
	if pushed != "" {
		into = append(into, source{pushed, "what was pushed before", "Merge what was pushed before", "refs/factory/pushed"})
	}
	if foreign != "" {
		into = append(into, source{foreign, "what someone else pushed to " + branch + " at origin",
			"Merge what was pushed to " + branch + " at origin", "refs/factory/origin"})
	}
	return append(into, source{base, "the base branch " + baseBranch, "Merge branch '" + baseBranch + "'", baseRef})
}

// mergeAll checks out the job's commit and merges the sources into it. It
// returns findings if that is not possible.
func mergeAll(ctx context.Context, repo *gitx.Checkout, j job.Job, into []source) (findings string, err error) {
	if err := repo.Start(ctx, j.Branch, j.Head); err != nil {
		return "", err
	}
	// What does not check out cleanly would make the merge fail.
	if findings, err := impure(ctx, repo); err != nil || findings != "" {
		return findings, err
	}
	for _, m := range into {
		related, err := repo.Related(ctx, m.commit)
		if err != nil {
			return "", err
		}
		if !related {
			return unrelated(j.Branch, m, repo.Dir), nil
		}
		conflict, err := repo.Merge(ctx, m.commit, m.message)
		if err != nil {
			return "", err
		}
		if conflict != nil {
			return conflictIn(m, repo.Dir, *conflict), nil
		}
	}
	for _, m := range into {
		if contained, err := repo.Contains(ctx, m.commit); err != nil {
			return "", err
		} else if !contained {
			return "", fmt.Errorf("%s is not in the merge result", m.commit)
		}
	}
	return "", repo.Renew(ctx)
}

// inspect looks for what the job may not change, then runs the gates of the
// config pinned at base. The checkout is at j.Head.
func (e *Engine) inspect(ctx context.Context, h *job.Handle, repo *gitx.Checkout, into []source, base string, pinned pin, approved plan.Plan) (verdict, error) {
	j := &h.Job
	cfg := pinned.cfg
	paths, err := repo.ChangedPaths(ctx, base)
	if err != nil {
		return verdict{}, err
	}
	if len(paths) == 0 {
		return verdict{findings: nothingBuilt(j.Branch)}, nil
	}
	guarded := cfg
	guarded.Protected = protectedOf(cfg, approved)
	if refused := notNamed(guarded.ProtectedMatches(paths), approved.Protected); len(refused) > 0 {
		return verdict{findings: protectedChanged(refused, repo.Dir, into), protected: quoted(refused)}, nil
	}
	links, err := repo.BadLinks(ctx, base)
	if err != nil {
		return verdict{}, err
	}
	if len(links) > 0 {
		return verdict{findings: badLinks(links)}, nil
	}
	if findings, err := impure(ctx, repo); err != nil || findings != "" {
		return verdict{findings: findings}, err
	}

	// Whatever is in the place of the results is not from this run.
	dir := e.gatesPath(*j)
	if err := gitx.RemoveTree(dir); err != nil {
		return verdict{}, err
	}
	outcomes, err := check.Run(ctx, repo.Dir, cfg.Gates, dir, e.path(j.ID, gatesDir+pidSuffix), cfg.Limits.StepTimeout)
	if err != nil {
		// A gate can make it impossible to run the next one.
		if _, gone := os.Stat(repo.Dir + "/."); ctx.Err() == nil && len(outcomes) > 0 && gone != nil {
			return verdict{findings: brokenCheckout(gone, outcomes)}, nil
		}
		return verdict{}, err
	}
	// Else a gate could make the config what passes it.
	if hash, err := e.configHash(ctx); err != nil {
		return verdict{}, err
	} else if hash != pinned.hash {
		return verdict{stuck: e.configMoved(j.ID)}, nil
	}
	if err := allRan(outcomes, cfg.Gates); err != nil {
		return verdict{}, err
	}
	findings, err := afterChecks(ctx, *j, repo, outcomes, NotThisTask(approved))
	if err != nil || findings != "" {
		return verdict{findings: findings}, err
	}
	j.CheckedHead, j.CheckedBase, j.ConfigHash = j.Head, base, pinned.hash
	return verdict{}, nil
}

// configMoved is why a job is stuck whose config changed while its gates ran.
// The job's code can write to the config like to any file of the owner's.
func (e *Engine) configMoved(id int) string {
	return fmt.Sprintf("the config changed while the gates ran, so they did not check with the config there is now. "+
		"The gates run the job's code, which can write to %s as to any of your files: the files there now may be what it wrote, "+
		"so look at them before `factory rework %d`", e.LocalConfig, id)
}

// impure tells what is wrong with a checkout that is not as committed.
func impure(ctx context.Context, repo *gitx.Checkout) (string, error) {
	dirty, err := repo.Dirty(ctx)
	if err != nil || dirty == "" {
		return "", err
	}
	return "A fresh checkout of your branch is not as committed, for example because of names that differ only in case, " +
		"or line endings that .gitattributes does not allow. Listed as by `git status --porcelain`:\n\n" + lines(strings.Split(dirty, "\n")), nil
}

// afterChecks tells what is wrong with the outcomes of the gates, or with
// what they did to the checkout. Only a gate that must pass fails the pass:
// those in aside are not this task.
func afterChecks(ctx context.Context, j job.Job, repo *gitx.Checkout, outcomes []check.Outcome, aside map[string]bool) (string, error) {
	var findings []string
	if anyFailed(required(outcomes, aside)) {
		findings = append(findings, check.ReportAside(outcomes, aside))
	}
	after, err := repo.After(ctx)
	if errors.Is(err, gitx.ErrCheckout) {
		findings = append(findings, brokenCheckout(err, outcomes))
		return strings.Join(findings, "\n"), nil
	}
	if err != nil {
		return "", err
	}
	if after.Changes != "" {
		findings = append(findings, "Running the gates changed tracked files, so they did not check what is committed. "+
			"Commit what they should change, or make them leave it alone.\n\n"+
			lines(strings.Split(after.Changes, "\n"))+"\nThe gates:\n\n"+commands(outcomes))
	}
	if after.Branch != j.Branch || after.Head != j.Head {
		findings = append(findings, fmt.Sprintf("Running the gates moved the repository from branch %s at %s to %s at %s. "+
			"A gate must not commit, or switch branches.\n\nThe gates:\n\n%s", j.Branch, j.Head, branchName(after.Branch), after.Head, commands(outcomes)))
	}
	return strings.Join(findings, "\n"), nil
}

// allRan makes sure that the outcomes are those of the configured gates.
func allRan(outcomes []check.Outcome, checks []string) error {
	ran := make([]string, len(outcomes))
	for i, o := range outcomes {
		ran[i] = o.Command
	}
	if len(checks) == 0 || !slices.Equal(ran, checks) {
		return fmt.Errorf("the gates that ran are %q, but the configured ones are %q", ran, checks)
	}
	return nil
}

// findingsPath is what the verify of the job's pass found.
func (e *Engine) findingsPath(j job.Job) string {
	return filepath.Join(e.Store.PassDir(j.ID, j.Pass), findingsFile)
}

// gatesPath is where the gates of the job's pass write their output.
func (e *Engine) gatesPath(j job.Job) string {
	return filepath.Join(e.Store.PassDir(j.ID, j.Pass), gatesDir)
}

func (e *Engine) writeFindings(j job.Job, findings string) error {
	path := e.findingsPath(j)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, findings)
}

// checkedCurrent tells whether head is the commit that passed the gates. Any
// other commit needs them again.
func checkedCurrent(h *job.Handle, head string) bool {
	return head != "" && h.Job.CheckedHead == head
}

// notNamed returns the paths that the plan does not name as ones to change.
func notNamed(paths []string, named []plan.ProtectedPath) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		path = strings.ToLower(path)
		return slices.ContainsFunc(named, func(p plan.ProtectedPath) bool {
			entry := strings.ToLower(p.Path)
			return path == entry || strings.HasSuffix(entry, "/") && strings.HasPrefix(path, entry)
		})
	})
}

// The findings of the verify follow, for the manager and the workers to act
// on.

func branchName(branch string) string {
	if branch == "" {
		return "no branch (detached HEAD)"
	}
	return "branch " + branch
}

func nothingBuilt(branch string) string {
	return fmt.Sprintf("Branch %s has no changes compared to the base branch. Do the work and commit it on this branch.\n", branch)
}

// toFetch is the command with which a worker gets a source from the
// checkout in dir: the program writes nothing in a worker's clone.
func toFetch(dir, ref string) string {
	return "git fetch " + shellQuote(dir) + " +" + ref + ":" + ref
}

// shellQuote makes one word of s for a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func conflictIn(m source, dir string, c gitx.Conflict) string {
	text := fmt.Sprintf("%s, at %s, cannot be merged into your branch without conflicts. "+
		"Run these commands, resolve the conflicts and commit the merge:\n\n%s\n",
		strings.ToUpper(m.what[:1])+m.what[1:], m.commit, lines([]string{toFetch(dir, m.ref), "git merge " + m.ref}))
	if len(c.Paths) == 0 {
		return text + "What git says:\n\n" + lines(strings.Split(c.Output, "\n"))
	}
	return text + "Files with conflicts:\n\n" + lines(quoted(c.Paths))
}

func brokenCheckout(err error, outcomes []check.Outcome) string {
	return fmt.Sprintf("After the gates, the repository they ran in cannot be used: %v\n\n"+
		"The gates must not change the checkout or its repository. Those that ran:\n\n%s", err, commands(outcomes))
}

func unrelated(branch string, m source, dir string) string {
	return fmt.Sprintf("Branch %s has no history in common with %s, at %s. Get that with the command below, and redo your commits on top of %s.\n\n%s",
		branch, m.what, m.commit, m.ref, lines([]string{toFetch(dir, m.ref)}))
}

func badLinks(links []gitx.Link) string {
	list := make([]string, len(links))
	for i, l := range links {
		list[i] = l.String()
	}
	return "These symbolic links lead outside the repository, where nobody else has what is there, or could do so. " +
		"Commit a copy of the content, or a link that has no `..` in its target and is not absolute.\n\n" + lines(list)
}

func protectedChanged(paths []string, dir string, into []source) string {
	var commands, merged []string
	// The change may have come with one of them.
	for _, m := range into {
		if m.ref != baseRef {
			merged = append(merged, m.what+" at "+m.commit)
			commands = append(commands, toFetch(dir, m.ref), "git merge "+m.ref)
		}
	}
	text := "These protected paths were changed although the plan did not name them. Unless the current plan names one, " +
		"undo its change and commit that, with these commands, or `git rm` if it is new.\n\n"
	if merged != nil {
		text = "These protected paths were changed although the plan did not name them, by your branch merged with " +
			strings.Join(merged, " and ") + ". Unless the current plan names one, undo its change and commit that, " +
			"with these commands, which merge that first, or `git rm` if it is new.\n\n"
	}
	commands = append(commands, toFetch(dir, baseRef), "git checkout "+baseRef+" -- <path>")
	return text + lines(commands) + "\nThe paths:\n\n" + lines(quoted(paths))
}

// commands lists the gates that ran.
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
