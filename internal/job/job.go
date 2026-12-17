// Package job is the factory's durable job store: one directory per job,
// guarded by file locks so several factory processes can share it.
package job

import (
	"strings"
	"time"
)

// Stage is where a job is in its life. Ready is the gate before publishing:
// the gates and reviewers have passed, and the owner opens the PR with
// `factory publish`.
type Stage string

const (
	Queued     Stage = "queued"
	Planning   Stage = "planning"
	PlanReady  Stage = "plan-ready"
	Approved   Stage = "approved"
	Rework     Stage = "rework"
	Working    Stage = "working"
	Publishing Stage = "publishing"
	Ready      Stage = "ready"
	PROpen     Stage = "pr-open"
	Stuck      Stage = "stuck"
	Done       Stage = "done"
	Closed     Stage = "closed"
	Dropped    Stage = "dropped"
)

// Phase is the step of a pass that a working job is in.
type Phase string

const (
	PhaseNext      Phase = "next"
	PhaseWork      Phase = "work"
	PhaseMerge     Phase = "merge"
	PhaseVerify    Phase = "verify"
	PhaseIntegrity Phase = "integrity"
	PhaseReview    Phase = "review"
)

// Piece is one part of a pass's work, given to one worker.
type Piece struct {
	// K is the piece's number within the pass, from 1.
	K           int
	Instruction string
	Area        string
	// State is "pending", "done", "failed", "merged", "conflict" or "dropped".
	State string
	// Head is the worker's commit, once it is taken.
	Head string
	// Why is what happened to a failed, conflicting or dropped piece, for the
	// manager.
	Why string
	// Tokens is what the workers of the piece have used, also those that
	// failed or were stopped. A piece that is run again adds to it.
	Tokens int64
}

// OpenWork is what is left to do after a pass. A pass made progress if some
// part of it went down and no other part went up.
type OpenWork struct {
	// Red is the red must-pass gates, in config order.
	Red []string
	// Hashes is the hash of each red gate's normalized output.
	Hashes map[string]string
	// Failures is how often the manager has failed each red gate.
	Failures map[string]int
	// Findings is the open findings, the integrity check's and the reviewers'.
	Findings int
}

// Job is the persisted state of one feature.
type Job struct {
	ID      int
	Slug    string
	Feature string
	Stage   Stage
	// After is the job that must be merged before this one is planned, or 0.
	After int
	// Next is where a stuck or rework job re-enters: a stage, or the name of
	// a phase of the working stage.
	Next Stage
	// Cost is the tokens the job has used.
	Cost     int64
	PlanHash string
	// Phase and Pass say where a working job is, Pieces are the pieces of
	// the pass that PiecesPass says, and Progress is the open work after each
	// pass, from the first whose gates ran. Unknown counts the passes before
	// that one. TaskHead is the head of the task branch in the task
	// repository.
	Phase  Phase
	Pass   int
	Pieces []Piece
	// PiecesPass is the pass that Pieces are of. The pieces stay when the job
	// goes on to the next pass, until the manager has decided that one.
	PiecesPass int
	Progress   []OpenWork
	Unknown    int
	TaskHead   string
	// GatesBase is the commit of the base branch that the plan's gate states
	// are from.
	GatesBase string
	Branch    string
	// Head is what the task head became in the last verify, with the base
	// and what others pushed merged in.
	Head string
	// CheckedHead is the commit that passed the gates, and CheckedBase the
	// commit of the base branch that is merged into it.
	CheckedHead string
	CheckedBase string
	// ConfigHash is what the local config was when the gates passed, or ""
	// if it was the repo's.
	ConfigHash string
	// PushedHead is the commit that was last pushed. Later ones descend from
	// it, because nothing is ever force-pushed.
	PushedHead string
	// PushingHead is a commit whose push was begun, if origin is not known to
	// have it. It may have arrived.
	PushingHead string
	// BaseReturns is how often the job went back from publishing to its gates
	// because the base branch had moved, since it was last published, approved
	// or reworked.
	BaseReturns int
	// ReviewedHead is the Head the reviewers last approved.
	ReviewedHead string
	PRURL        string
	// PROutdated means the PR is not for the plan as it is now, and
	// OutdatedComment that a comment on the PR says so.
	PROutdated      bool
	OutdatedComment bool
	StuckReason     string
	// BobFailed means the job is stuck because Bob failed, which may have
	// nothing to do with the job.
	BobFailed    bool
	RejectReason string
	Notes        []string
	Created      time.Time
}

const (
	maxSlug  = 40
	maxTitle = 72
)

// Slug turns feature text into a branch-safe name: lower-case ASCII letters
// and digits, runs of anything else collapsed to one "-", at most 40
// characters. It returns "job" when nothing usable is left.
func Slug(feature string) string {
	var b strings.Builder
	pendingDash := false
	for _, r := range feature {
		switch {
		case r >= 'A' && r <= 'Z':
			r += 'a' - 'A'
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		default:
			pendingDash = b.Len() > 0
			continue
		}
		if pendingDash {
			b.WriteByte('-')
			pendingDash = false
		}
		b.WriteRune(r)
	}
	slug := b.String()
	if len(slug) > maxSlug {
		slug = strings.TrimRight(slug[:maxSlug], "-")
	}
	if slug == "" {
		return "job"
	}
	return slug
}

// Title is the first non-empty line of the feature text with whitespace
// collapsed, cut to 72 runes. The stored feature text is never altered.
func Title(feature string) string {
	for _, line := range strings.Split(feature, "\n") {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		title := []rune(strings.Join(words, " "))
		if len(title) > maxTitle {
			title = title[:maxTitle]
		}
		return strings.TrimSpace(string(title))
	}
	return ""
}
