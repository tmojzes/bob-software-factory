package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/review"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// reviewAttempts is how often a reviewer may be asked: once and one retry.
const reviewAttempts = 2

// What the review step makes beside the verify directory, to replace it.
const (
	newSuffix = ".new"
	oldSuffix = ".old"
)

var (
	// errBadVerdict means a reviewer's final message has no verdict.
	errBadVerdict = errors.New("the review has no usable verdict")
	// errNoCheckout means the verify directory is gone. Only the verify
	// makes another, since it is what merges the commit.
	errNoCheckout = errors.New("the checkout of the checked commit is gone")
)

// reviewing is one reviewer's part of the review step.
type reviewing struct {
	review.Reviewer
	// message is the review, once there is one with a verdict.
	message string
	// fresh means that the message is from this step.
	fresh bool
	// err is why there is none, if the reviewer has been asked.
	err error
}

// retriable tells whether the reviewer, having failed, may be asked again.
func (r *reviewing) retriable() bool {
	return errors.Is(r.err, errBadVerdict) || errors.Is(r.err, runtime.ErrFailed)
}

// problem is what was wrong with the reviewer's last verdict.
func (r *reviewing) problem() string {
	if errors.Is(r.err, errBadVerdict) {
		return r.err.Error()
	}
	return ""
}

// answered takes in how Bob ended.
func (r *reviewing) answered(res runtime.Result, err error) {
	if err == nil {
		if _, err = review.ParseVerdict(res.Final); err != nil {
			err = fmt.Errorf("%w: %w", errBadVerdict, err)
		}
	}
	if r.err = err; err == nil {
		r.message, r.fresh = res.Final, true
	}
}

// reviewPhase has the reviewers judge the commit that passed the gates. It
// may be repeated at any point: it makes the checkout that they read anew, and
// keeps only reviews of the same commit, for the same plan, by the same
// instructions.
func (e *Engine) reviewPhase(ctx context.Context, h *job.Handle, cfg config.Config) error {
	j := &h.Job
	if err := e.killLeftovers(j.ID); err != nil {
		return halt(ctx, h, err)
	}
	planMD, approved, err := e.approvedPlan(*j)
	if err != nil {
		return halt(ctx, h, err)
	}
	if j.CheckedHead == "" || j.CheckedBase == "" {
		return e.recheck(h, "no commit has passed the gates")
	}
	if changed, err := e.configChanged(ctx, *j); err != nil {
		return halt(ctx, h, err)
	} else if changed {
		return e.recheck(h, errConfigChanged.Error())
	}
	j.ReviewedHead = ""
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	repo, err := e.renewCheckout(ctx, *j)
	switch {
	case err == nil:
	case errors.Is(err, errNoCheckout):
		return e.recheck(h, err.Error())
	case ctx.Err() == nil && errors.Is(err, gitx.ErrCheckout):
		return e.stick(h, "the checked commit cannot be taken from the repository that the gates ran in: "+err.Error(), at(job.PhaseVerify))
	default:
		return e.giveUpAt(ctx, h, err, at(job.PhaseReview))
	}
	reviewers, err := e.reviewers(ctx, *j, cfg.Base)
	if errors.Is(err, errConfigChanged) {
		return e.recheck(h, err.Error())
	}
	if err != nil {
		// The base branch may not have any more what it had when the commit
		// was checked. A local config is not on it.
		if j.ConfigHash != "" {
			return halt(ctx, h, err)
		}
		if base, baseErr := repo.FetchBase(ctx, e.Owner, cfg.Base); baseErr == nil && base != j.CheckedBase {
			return e.recheck(h, "the base branch has moved: "+err.Error())
		}
		return halt(ctx, h, err)
	}
	e.say("job %d: pass %d, review", j.ID, j.Pass)
	if err := e.askAll(ctx, h, cfg, repo, planMD, approved, reviewers); err != nil {
		return halt(ctx, h, err)
	}
	return e.concludeReview(ctx, h, repo, reviewers, cfg.AutoPublish)
}

// concludeReview moves the job on to where the reviews send it.
func (e *Engine) concludeReview(ctx context.Context, h *job.Handle, repo *gitx.Checkout, reviewers []*reviewing, autoPublish bool) error {
	changed, err := changedSince(ctx, repo, h.Job.CheckedHead)
	if err != nil {
		return halt(ctx, h, errors.Join(notTheirs(reviewers), err))
	}
	if changed == "" {
		// Not before it is known that this is what the reviewers have read.
		if err := e.saveReviews(h.Job, reviewers); err != nil {
			return halt(ctx, h, errors.Join(notTheirs(reviewers), err))
		}
	}
	if err := notTheirs(reviewers); err != nil || ctx.Err() != nil {
		return halt(ctx, h, err)
	}
	if changed != "" {
		return e.stick(h, "what the reviewers read was changed while they did, so their reviews do not count:\n\n"+changed, at(job.PhaseReview))
	}
	messages, wanted := map[string]string{}, map[string]string{}
	var failed []error
	for _, r := range reviewers {
		if r.err != nil {
			failed = append(failed, fmt.Errorf("reviewer %s: %w", r.Name, r.err))
			continue
		}
		verdict, err := review.ParseVerdict(r.message)
		if err != nil {
			return halt(ctx, h, err)
		}
		messages[r.Name] = r.message
		if verdict == review.Changes {
			wanted[r.Name] = r.message
		}
	}
	switch {
	case len(failed) > 0:
		// For the manager, if the owner has it go on first.
		if err := e.keepFindings(h.Job, wanted); err != nil {
			return halt(ctx, h, err)
		}
		return e.giveUpAt(ctx, h, errors.Join(failed...), at(job.PhaseReview))
	case len(wanted) > 0:
		// Before the phase, so that a crash cannot lose them.
		if err := e.keepFindings(h.Job, wanted); err != nil {
			return halt(ctx, h, err)
		}
		e.say("job %d: the reviewers want changes: %s", h.Job.ID, strings.Join(slices.Sorted(maps.Keys(wanted)), ", "))
		return e.toNextPass(ctx, h)
	case len(messages) == 0:
		return halt(ctx, h, errors.New("there are no reviewers"))
	}
	if err := e.keepFindings(h.Job, nil); err != nil {
		return halt(ctx, h, err)
	}
	next := job.Ready
	if autoPublish {
		next = job.Publishing
	}
	h.Job.ReviewedHead, h.Job.Stage = h.Job.CheckedHead, next
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: the reviewers have passed it", h.Job.ID)
	return nil
}

// keepFindings makes what the reviewers of the pass want changed what these
// reviewers want, instead of what those of an earlier attempt wanted, if
// there is anything. The reviews are in the order of the reviewers' names.
func (e *Engine) keepFindings(j job.Job, wanted map[string]string) error {
	path := filepath.Join(e.Store.PassDir(j.ID, j.Pass), reviewsFile)
	if len(wanted) == 0 {
		return removeFile(path)
	}
	var reviews []string
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		reviews = append(reviews, wanted[name])
	}
	data, err := json.MarshalIndent(reviews, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, string(data)+"\n")
}

// notTheirs is the error that is not the job's own fault, if a reviewer has
// one. Bob's being unavailable comes first, since it ends the others.
func notTheirs(reviewers []*reviewing) error {
	var found error
	for _, r := range reviewers {
		if r.err == nil || isOwnFault(r.err) {
			continue
		}
		if errors.Is(r.err, runtime.ErrUnavailable) {
			return fmt.Errorf("reviewer %s: %w", r.Name, r.err)
		}
		if found == nil {
			found = fmt.Errorf("reviewer %s: %w", r.Name, r.err)
		}
	}
	return found
}

// recheck sends the job back to the verify of its pass.
func (e *Engine) recheck(h *job.Handle, why string) error {
	forgetResults(&h.Job)
	h.Job.Stage, h.Job.Phase = job.Working, job.PhaseVerify
	if err := h.Save(); err != nil {
		return fmt.Errorf("job %d: %w", h.Job.ID, err)
	}
	e.say("job %d: back to the gates: %s", h.Job.ID, why)
	return nil
}

// renewCheckout replaces the verify directory by a checkout of nothing but
// the commit that passed the gates. What the gates, or an interrupted
// attempt, have left there is gone, and can have changed nothing about the
// commit, which is fetched by its hash.
func (e *Engine) renewCheckout(ctx context.Context, j job.Job) (*gitx.Checkout, error) {
	dir := e.path(j.ID, verifyDir)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, errNoCheckout
	} else if err != nil {
		return nil, err
	}
	return e.checkoutAt(ctx, j, &gitx.Checkout{Dir: dir}, j.CheckedHead)
}

// checkoutAt replaces the verify directory, if there is one, by a checkout of
// nothing but head, which is fetched from the repository from.
func (e *Engine) checkoutAt(ctx context.Context, j job.Job, from *gitx.Checkout, head string) (*gitx.Checkout, error) {
	dir := e.path(j.ID, verifyDir)
	for _, left := range []string{dir + newSuffix, dir + oldSuffix} {
		if err := gitx.RemoveTree(left); err != nil {
			return nil, err
		}
	}
	repo, err := e.Owner.NewCheckout(ctx, dir+newSuffix)
	if err != nil {
		return nil, err
	}
	if err := repo.FetchFrom(ctx, from, head); err != nil {
		return nil, err
	}
	if err := repo.Start(ctx, j.Branch, head); err != nil {
		return nil, err
	}
	// A crash in between means that the gates are repeated.
	if err := os.Rename(dir, dir+oldSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.Rename(dir+newSuffix, dir); err != nil {
		return nil, err
	}
	return &gitx.Checkout{Dir: dir}, gitx.RemoveTree(dir + oldSuffix)
}

// changedSince tells how a checkout, which something ran in, differs from a
// fresh one of head. It is "" if it does not.
func changedSince(ctx context.Context, repo *gitx.Checkout, head string) (string, error) {
	after, err := repo.After(ctx)
	if errors.Is(err, gitx.ErrCheckout) {
		return err.Error() + "\n", nil
	}
	if err != nil {
		return "", err
	}
	if after.Head != head {
		return fmt.Sprintf("The checkout is at %s instead of %s.\n", after.Head, head), nil
	}
	dirty, err := repo.Dirty(ctx)
	if err != nil || dirty == "" {
		return "", err
	}
	return lines(strings.Split(dirty, "\n")), nil
}

// reviewers are those that the config names on the commit of the base branch
// that the job was checked with, with their instructions on that commit, and
// the reviews they have made already. With a local config, they are those it
// names, with the instructions in its directory, as they were read with it.
// It is errConfigChanged if that is not the config the job was checked with.
func (e *Engine) reviewers(ctx context.Context, j job.Job, branch string) ([]*reviewing, error) {
	pinned, err := e.pinned(ctx, j.CheckedBase, branch)
	if err != nil {
		return nil, err
	}
	if pinned.hash != j.ConfigHash {
		return nil, errConfigChanged
	}
	loaded, err := review.Load(ctx, pinned.reviewers, pinned.cfg.Reviewers)
	if err != nil {
		return nil, err
	}
	out := make([]*reviewing, len(loaded))
	for i, r := range loaded {
		out[i] = &reviewing{Reviewer: r}
		saved, err := e.readReview(j, r.Name)
		if err != nil {
			return nil, err
		}
		if saved.reviewOf == whatReviewed(j, r) {
			if _, err := review.ParseVerdict(saved.Message); err == nil {
				out[i].message = saved.Message
			}
		}
	}
	return out, nil
}

// askAll asks the reviewers that have no review yet, and once more those
// whose verdict cannot be used and those for whom Bob failed. How it went is
// in the reviewers: an error means that it could not be recorded.
func (e *Engine) askAll(ctx context.Context, h *job.Handle, cfg config.Config, repo *gitx.Checkout, planMD string, approved plan.Plan, reviewers []*reviewing) error {
	diff, err := repo.Diff(ctx, h.Job.CheckedBase)
	if err != nil {
		return err
	}
	outcomes, err := e.outcomes(h.Job)
	if err != nil {
		return err
	}
	report := check.ReportAside(outcomes, NotThisTask(approved))
	for attempt := range reviewAttempts {
		var asked []*reviewing
		var prompts []string
		for _, r := range reviewers {
			if attempt == 0 && r.message == "" || attempt > 0 && r.retriable() {
				asked = append(asked, r)
				prompts = append(prompts, prompt.Review(r.Reviewer, planMD, diff, report, r.problem()))
			}
		}
		if len(asked) == 0 {
			break
		}
		if attempt > 0 {
			e.say("job %d: asking again: %s", h.Job.ID, names(asked))
		}
		if err := e.ask(ctx, h, cfg, repo, asked, prompts); err != nil {
			return err
		}
		if ctx.Err() != nil || notTheirs(reviewers) != nil {
			break
		}
	}
	return nil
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

// maxChanged is how many changed files notThisTaskReport lists.
const maxChanged = 200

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

// longestBackticks is the length of the longest run of backticks in s.
func longestBackticks(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// oneLine puts s, which may span lines, on one.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// codeSpan quotes s as inline code, whatever backticks it holds.
func codeSpan(s string) string {
	ticks := strings.Repeat("`", longestBackticks(s)+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return ticks + s + ticks
}

func names(reviewers []*reviewing) string {
	list := make([]string, len(reviewers))
	for i, r := range reviewers {
		list[i] = r.Name
	}
	return strings.Join(list, ", ")
}

// ask runs Bob for all these reviewers at once. It waits for all of them, and
// records what each one cost and said. One that fails does not stop the
// others, unless that is because Bob is unavailable.
func (e *Engine) ask(ctx context.Context, h *job.Handle, cfg config.Config, repo *gitx.Checkout, asked []*reviewing, prompts []string) error {
	common := withinLimits(runtime.Request{Dir: repo.Dir, ReadOnly: true}, cfg.Limits)
	// The reviewers run at once, so they share the job's one channel: a note
	// steered to the job reaches one of them at its next turn.
	steer, done := e.steering(h.Job.ID)
	defer done()
	common.Steer = steer
	requests := make([]runtime.Request, len(asked))
	for i, r := range asked {
		if r.err == nil {
			// Left by an interrupted attempt; the step starts over.
			for _, ext := range []string{".jsonl", ".jsonl.stderr", ".md"} {
				if err := removeFile(e.reviewPath(h.Job, r.Name, ext)); err != nil {
					return err
				}
			}
		}
		requests[i] = common
		requests[i].Agent = runtime.Reviewer(r.Name)
		requests[i].Model = cfg.Models.Reviewer
		requests[i].Prompt = prompts[i]
		requests[i].TranscriptPath = e.reviewPath(h.Job, r.Name, ".jsonl")
		requests[i].Bus = e.stepBus(h.Job.ID, requests[i].Agent)
		requests[i] = e.primed(h.Job, requests[i])
	}

	type answer struct {
		r   *reviewing
		res runtime.Result
		err error
	}
	answers := make(chan answer, len(asked))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, r := range asked {
		group.Go(func() error {
			res, err := e.callStep(groupCtx, requests[i])
			answers <- answer{r, res, err}
			if errors.Is(err, runtime.ErrUnavailable) {
				return err // which ends the others
			}
			return nil
		})
	}
	var unsaved error
	for range asked {
		a := <-answers
		unsaved = errors.Join(unsaved, addCost(h, a.res.Usage.Total()))
		if a.err == nil || a.res.Final != "" {
			unsaved = errors.Join(unsaved, writeAtomic(e.reviewPath(h.Job, a.r.Name, ".md"), a.res.Final))
		}
		a.r.answered(a.res, a.err)
		unsaved = errors.Join(unsaved, e.logStep(h.Job, runtime.Reviewer(a.r.Name), a.res, a.err))
	}
	group.Wait() // its error is that of a reviewer
	if unsaved != nil {
		return errors.Join(unsaved, notTheirs(asked))
	}
	return nil
}

// savedReview is a review and what it is of.
type savedReview struct {
	reviewOf
	Message string
}

// reviewOf is what a review is of. For anything else, it does not count.
type reviewOf struct {
	Head, Base, PlanHash string
	// Instructions is the hash of what the reviewer was told to look for.
	Instructions string
	// Config is the job's ConfigHash.
	Config string
}

// whatReviewed is what a review by r has to be of to count for the job.
func whatReviewed(j job.Job, r review.Reviewer) reviewOf {
	return reviewOf{Head: j.CheckedHead, Base: j.CheckedBase, PlanHash: j.PlanHash, Instructions: plan.Hash([]byte(r.Instructions)), Config: j.ConfigHash}
}

// reviewPath is a file of a reviewer in the job's pass.
func (e *Engine) reviewPath(j job.Job, name, ext string) string {
	return filepath.Join(e.Store.PassDir(j.ID, j.Pass), "review-"+name+ext)
}

// readReview returns a saved review of the job's pass, if there is one that
// can be read.
func (e *Engine) readReview(j job.Job, name string) (savedReview, error) {
	var saved savedReview
	path := e.reviewPath(j, name, ".json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return saved, nil
	}
	if err != nil {
		return saved, err
	}
	if json.Unmarshal(data, &saved) != nil {
		return savedReview{}, nil
	}
	return saved, nil
}

// saveReviews saves the reviews that were made in this step.
func (e *Engine) saveReviews(j job.Job, reviewers []*reviewing) error {
	for _, r := range reviewers {
		if !r.fresh {
			continue
		}
		data, err := json.MarshalIndent(savedReview{whatReviewed(j, r.Reviewer), r.message}, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomic(e.reviewPath(j, r.Name, ".json"), string(data)+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// outcomes are those of the gates of the job's pass.
func (e *Engine) outcomes(j job.Job) ([]check.Outcome, error) {
	return readOutcomes(filepath.Join(e.gatesPath(j), gatesFile))
}
