package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/review"
)

// maxBaseReturns is how often a job may go back to its gates because the
// base branch has moved. On a busy one it would never be published otherwise.
const maxBaseReturns = 3

// maxTail is how many bytes of a gate's output the PR shows at most, and
// maxTailLines how many lines.
const (
	maxTail      = 8 << 10
	maxTailLines = 40
)

// errUnproven means there is no proof that the commit to publish has passed
// the gates and all reviewers.
var errUnproven = errors.New("the commit may not be published")

// proof is the evidence that a commit may be published.
type proof struct {
	head, base string
	repo       *gitx.Checkout
	// cfg is the config that the commit was checked with.
	cfg      config.Config
	planMD   string
	goal     string
	unproven []string
	// gateFiles are those of the approved plan.
	gateFiles []string
	outcomes  []check.Outcome
	// aside are the gates that the plan lets the job leave failing.
	aside    map[string]bool
	messages map[string]string
}

// publishStep pushes the commit that has passed the gates and all reviewers,
// and opens a PR for it or updates the one there is. It may be repeated at any
// point. Without proof it pushes nothing and calls gh for nothing.
func (e *Engine) publishStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	j := &h.Job
	if err := e.killLeftovers(j.ID); err != nil {
		return halt(ctx, h, err)
	}
	if changed, err := e.configChanged(ctx, *j); err != nil {
		return halt(ctx, h, err)
	} else if changed {
		return e.recheck(h, errConfigChanged.Error())
	}
	p, err := e.prove(ctx, h, cfg.Base)
	if err != nil {
		return halt(ctx, h, err)
	}
	host, err := e.Owner.OriginHost(ctx)
	if err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: publishing, round %d", j.ID, j.Round)
	moved, err := e.baseMoved(ctx, p, cfg.Base)
	if err != nil {
		return halt(ctx, h, err)
	}
	if moved && j.BaseReturns < maxBaseReturns {
		j.BaseReturns++
		return e.recheck(h, "the base branch has moved")
	}
	if moved {
		p.unproven = append(p.unproven, fmt.Sprintf("The base branch %s has moved since this was checked. It was checked with %s at commit %s.", cfg.Base, cfg.Base, p.base))
	}
	body, err := e.body(ctx, p)
	if err != nil {
		return halt(ctx, h, err)
	}
	if err := e.push(ctx, h, host, p); err != nil || j.Stage != job.Publishing {
		return err
	}
	url, err := e.Forge.Upsert(ctx, forge.PR{
		Dir:    e.Owner.Dir,
		Host:   host,
		Base:   cfg.Base,
		Branch: j.Branch,
		Title:  job.Title(j.Feature),
		Body:   body,
	})
	if err != nil {
		return e.notPublished(ctx, h, host, err)
	}
	j.Stage, j.PRURL, j.BaseReturns = job.PROpen, url, 0
	j.PROutdated, j.OutdatedComment = false, false
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: the PR is ready for you: %s", j.ID, url)
	return nil
}

// prove returns the proof that the job's commit may be published, or an
// error. It is errUnproven if the proof is not complete.
func (e *Engine) prove(ctx context.Context, h *job.Handle, branch string) (proof, error) {
	j := h.Job
	missing := func(format string, args ...any) (proof, error) {
		return proof{}, fmt.Errorf("%w: "+format, append([]any{errUnproven}, args...)...)
	}
	if j.CheckedHead == "" || j.CheckedBase == "" {
		return missing("no commit has passed the gates")
	}
	if j.ReviewedHead != j.CheckedHead {
		return missing("%s has passed the gates, but the reviewers have passed %q", j.CheckedHead, j.ReviewedHead)
	}
	current, err := e.planCurrent(ctx, h)
	if err != nil {
		return proof{}, err
	}
	if !current {
		return proof{}, errPlanChanged
	}
	p := proof{head: j.CheckedHead, base: j.CheckedBase, repo: &gitx.Checkout{Dir: e.path(j.ID, verifyDir)}, messages: map[string]string{}}
	planMD, approved, err := e.approvedPlan(j)
	if err != nil {
		return proof{}, err
	}
	p.planMD, p.goal, p.unproven = planMD, approved.Goal, slices.Clone(approved.Unproven)
	p.gateFiles, p.aside = slices.Clone(approved.GateFiles), notThisTask(mustPass(approved))

	after, err := p.repo.After(ctx)
	if ctx.Err() == nil && errors.Is(err, gitx.ErrCheckout) {
		return missing("%v", err)
	}
	if err != nil {
		return proof{}, err
	}
	if after.Head != p.head {
		return missing("%s was checked and reviewed, but the checkout is at %s", p.head, after.Head)
	}
	if known, err := e.Owner.Has(ctx, p.base); err != nil {
		return proof{}, err
	} else if !known {
		return missing("%s is not a commit of the base branch", p.base)
	}
	pinned, err := e.pinned(ctx, p.base, branch)
	// A config that can no longer be read, as one in an older format.
	if bad := (badConfig{}); errors.As(err, &bad) {
		return missing("the config at %.12s that the job was checked with cannot be used: %s: %v", p.base, config.Filename, bad.err)
	}
	if err != nil {
		return proof{}, err
	}
	if pinned.hash != j.ConfigHash {
		return missing("%v", errConfigChanged)
	}
	p.cfg = pinned.cfg
	if p.outcomes, err = e.outcomes(j); err != nil {
		return missing("%v", err)
	}
	if err := allRan(p.outcomes, p.cfg.Gates); err != nil {
		return missing("%v", err)
	}
	for _, o := range required(p.outcomes, p.aside) {
		if !o.Passed() {
			return missing("the gate %q has not passed", o.Command)
		}
	}
	if len(p.cfg.Reviewers) == 0 {
		return missing("there are no reviewers")
	}
	// What they are told now, as the reviews have to be.
	reviewers, err := review.Load(ctx, pinned.reviewers, p.cfg.Reviewers)
	if err != nil {
		return proof{}, err
	}
	for _, r := range reviewers {
		saved, err := e.readReview(j, r.Name)
		if err != nil {
			return proof{}, err
		}
		if saved.reviewOf != whatReviewed(j, r) {
			return missing("reviewer %s has not reviewed %s with the instructions and config there are", r.Name, p.head)
		}
		if verdict, err := review.ParseVerdict(saved.Message); err != nil || verdict != review.Pass {
			return missing("reviewer %s has not passed %s", r.Name, p.head)
		}
		p.messages[r.Name] = saved.Message
	}
	return p, nil
}

// contains tells whether the commit to publish has another in its history.
func (p proof) contains(ctx context.Context, commit string) (bool, error) {
	// About one that is not there, git would not answer.
	known, err := p.repo.Has(ctx, commit)
	if err != nil || !known {
		return false, err
	}
	return p.repo.Contains(ctx, commit)
}

// baseMoved fetches the base branch and tells whether it has anything that
// the commit was not checked with.
func (e *Engine) baseMoved(ctx context.Context, p proof, branch string) (bool, error) {
	if err := e.Owner.Fetch(ctx, branch); err != nil {
		return false, err
	}
	// The repository is the program's own, so nothing else has locked it.
	if err := (&gitx.Clone{Dir: p.repo.Dir}).RemoveStaleLocks(); err != nil {
		return false, fmt.Errorf("%w: %v", errUnproven, err)
	}
	base, err := p.repo.FetchBase(ctx, e.Owner, branch)
	if err != nil {
		return false, err
	}
	if base == p.base {
		return false, nil
	}
	contained, err := p.repo.Contains(ctx, base)
	return !contained, err
}

// push makes the proven commit that of the job's branch at origin. Origin is
// asked what it has, before and after: what a push that was interrupted, or
// that failed, has done there cannot be known otherwise, and what is there has
// to be in all later commits, since nothing is ever forced: if it is not, the
// job goes back to its gates, which merge it. If the push fails for a reason
// that is the job's own, the job is stuck.
func (e *Engine) push(ctx context.Context, h *job.Handle, host string, p proof) error {
	j := &h.Job
	at, err := e.Owner.RemoteHead(ctx, j.Branch)
	if err != nil {
		return halt(ctx, h, fmt.Errorf("origin cannot be reached: %w", err))
	}
	if at == p.head {
		return e.arrived(ctx, h, at)
	}
	if at != "" && at == j.PushingHead {
		// Before it makes room for the next.
		if err := e.arrived(ctx, h, at); err != nil {
			return err
		}
	}
	if built, err := e.builtOn(ctx, h, p, at); err != nil || !built {
		return err
	}
	j.PushingHead = p.head
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	failed := e.Owner.Push(ctx, p.repo.Dir, p.head, j.Branch, e.path(j.ID, "push"+pidSuffix))
	if failed == nil {
		return e.arrived(ctx, h, p.head)
	}
	if ctx.Err() != nil {
		return halt(ctx, h, failed)
	}
	if at, err = e.Owner.RemoteHead(ctx, j.Branch); err != nil {
		return halt(ctx, h, fmt.Errorf("%w (and origin cannot be reached: %v)", failed, err))
	}
	if at == p.head {
		e.say("job %d: origin has the commit, although: %v", j.ID, failed)
		return e.arrived(ctx, h, at)
	}
	// Someone may have pushed in between.
	if built, err := e.builtOn(ctx, h, p, at); err != nil || !built {
		return err
	}
	return e.notPublished(ctx, h, host, failed)
}

// builtOn tells whether the commit to publish has at, what origin has on the
// job's branch, in its history, so that a push of it is not forced. If not,
// the job goes back to its gates, which merge at, so each commit that arrives
// at origin leads here once at most.
func (e *Engine) builtOn(ctx context.Context, h *job.Handle, p proof, at string) (bool, error) {
	if at == "" {
		return true, nil
	}
	contained, err := p.contains(ctx, at)
	if err != nil {
		return false, halt(ctx, h, err)
	}
	switch {
	case contained:
		return true, nil
	case at == h.Job.PushedHead:
		// It arrived after the check step had asked.
		return false, e.recheck(h, "a commit that was pushed before has arrived since")
	}
	return false, e.recheck(h, fmt.Sprintf("someone else has pushed %s to its branch at origin", at))
}

// arrived records that origin has a commit whose push was begun.
func (e *Engine) arrived(ctx context.Context, h *job.Handle, commit string) error {
	h.Job.PushedHead, h.Job.PushingHead = commit, ""
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	return nil
}

// notPublished ends a step in which a push or gh has failed. The job is stuck,
// unless it failed on this machine, or origin or the forge cannot be used at
// all: that would hit other jobs too.
func (e *Engine) notPublished(ctx context.Context, h *job.Handle, host string, err error) error {
	if errors.Is(err, gitx.ErrLocal) || errors.Is(err, forge.ErrLocal) {
		return halt(ctx, h, err)
	}
	if ctx.Err() == nil {
		if down := e.Owner.Reachable(ctx); down != nil {
			return halt(ctx, h, fmt.Errorf("%w (and origin cannot be reached: %v)", err, down))
		}
		if down := e.Forge.Available(ctx, host); down != nil {
			return halt(ctx, h, fmt.Errorf("%w (and %v)", err, down))
		}
	}
	if ctx.Err() != nil {
		return halt(ctx, h, err)
	}
	return e.stick(h, err.Error(), job.Publishing)
}

// body is the description of the PR. It is errUnproven if the output of a
// gate cannot be read.
func (e *Engine) body(ctx context.Context, p proof) (string, error) {
	paths, err := p.repo.ChangedPaths(ctx, p.base)
	if err != nil {
		return "", err
	}
	diff := ""
	guarded := p.cfg
	guarded.Protected = slices.Concat(p.cfg.Protected, p.gateFiles)
	// Without paths, it would be the whole diff.
	if protected := guarded.ProtectedMatches(paths); len(protected) > 0 {
		if diff, err = p.repo.Diff(ctx, p.base, protected...); err != nil {
			return "", err
		}
	}
	tails := map[string]string{}
	for _, o := range p.outcomes {
		// The gates write it again.
		if tails[o.Command], err = tail(o.OutputPath); err != nil {
			return "", fmt.Errorf("%w: the output of the gate %q cannot be read: %v", errUnproven, o.Command, err)
		}
	}
	return forge.Body(forge.Evidence{
		PlanMD:        p.planMD,
		Goal:          p.goal,
		ProtectedDiff: diff,
		Unproven:      p.unproven,
		Checks:        p.outcomes,
		NotThisTask:   p.aside,
		CheckTails:    tails,
		Verdicts:      p.messages,
	}), nil
}

// tail returns the last lines of a file, as plain text.
func tail(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(0, info.Size()-maxTail)
	data, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return "", err
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return unicode.ReplacementChar
	}, strings.ToValidUTF8(text, string(unicode.ReplacementChar)))
	kept := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if n := len(kept) - maxTailLines; n > 0 {
		kept = kept[n:]
	}
	return strings.Join(kept, "\n"), nil
}
