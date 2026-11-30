// Package job is the factory's durable job store: one directory per job,
// guarded by file locks so several factory processes can share it.
package job

import (
	"strings"
	"time"
)

// Stage is where a job is in its life.
type Stage string

const (
	Queued     Stage = "queued"
	Specing    Stage = "spec"
	SpecReady  Stage = "spec-ready"
	Approved   Stage = "approved"
	Rework     Stage = "rework"
	Building   Stage = "building"
	Checking   Stage = "checking"
	Reviewing  Stage = "reviewing"
	Publishing Stage = "publishing"
	PROpen     Stage = "pr-open"
	Stuck      Stage = "stuck"
	Done       Stage = "done"
	Closed     Stage = "closed"
	Dropped    Stage = "dropped"
)

// Job is the persisted state of one feature.
type Job struct {
	ID      int
	Slug    string
	Feature string
	Stage   Stage
	// Next is the stage a stuck or rework job re-enters.
	Next       Stage
	Round      int
	RoundsLeft int
	Cost       float64
	CostBudget float64
	SpecHash   string
	// BuilderTask is the Bob task a later round resumes, and BuilderCost what
	// it has cost so far, over all its runs.
	BuilderTask string
	BuilderCost float64
	Branch      string
	Head        string
	// CleanHead is set while the checks run: the commit the builder left,
	// with a clean tree. Anything else in the clone is then not its work.
	CleanHead string
	// CheckedHead is the commit that passed the checks, and CheckedBase the
	// commit of the base branch that is merged into it.
	CheckedHead string
	CheckedBase string
	// ReviewedHead is the Head the reviewers last approved.
	ReviewedHead string
	PRURL        string
	PROutdated   bool
	StuckReason  string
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
