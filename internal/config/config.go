// Package config parses the per-repo .factory.yml file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Filename is the per-repo config file the factory reads from the target repo.
const Filename = ".factory.yml"

// Limits bound a job. Cost figures are Bob's units.
type Limits struct {
	Rounds      int
	StepTimeout time.Duration
	StepCost    float64
	StepTurns   int
	JobCost     float64
}

// Config is a validated .factory.yml with defaults applied.
type Config struct {
	Base      string
	Checks    []string
	Reviewers []string
	Protected []string
	Limits    Limits
}

// alwaysProtected applies whatever the file lists.
var alwaysProtected = []string{".factory.yml", ".factory/"}

var (
	defaultReviewers = []string{"spec", "concurrency", "security"}
	defaultProtected = []string{".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml"}
	defaultLimits    = Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepCost: 5, StepTurns: 200, JobCost: 20}
	reviewerName     = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// raw mirrors the file. Limit fields are pointers so an explicit zero differs from absent.
type raw struct {
	Base      string     `yaml:"base"`
	Checks    []string   `yaml:"checks"`
	Reviewers []string   `yaml:"reviewers"`
	Protected []string   `yaml:"protected"`
	Limits    *rawLimits `yaml:"limits"`
}

type rawLimits struct {
	Rounds      *int     `yaml:"rounds"`
	StepTimeout *string  `yaml:"step-timeout"`
	StepCost    *float64 `yaml:"step-cost"`
	StepTurns   *int     `yaml:"step-turns"`
	JobCost     *float64 `yaml:"job-cost"`
}

// Parse decodes and validates a .factory.yml. Unknown keys are errors.
func Parse(data []byte) (Config, error) {
	var r raw
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%s: %w", Filename, err)
	}

	cfg := Config{
		Base:      "main",
		Reviewers: append([]string(nil), defaultReviewers...),
		Protected: append([]string(nil), defaultProtected...),
		Limits:    defaultLimits,
	}
	if r.Base != "" {
		cfg.Base = r.Base
	}
	if len(r.Checks) == 0 {
		return Config{}, errors.New("checks: at least one check is required")
	}
	cfg.Checks = r.Checks

	if r.Reviewers != nil {
		if len(r.Reviewers) == 0 {
			return Config{}, errors.New("reviewers: at least one reviewer is required")
		}
		for _, name := range r.Reviewers {
			if !reviewerName.MatchString(name) {
				return Config{}, fmt.Errorf("reviewers: %q must match %s", name, reviewerName)
			}
		}
		cfg.Reviewers = r.Reviewers
	}

	if r.Protected != nil {
		for _, entry := range r.Protected {
			if isGlob(entry) {
				if strings.HasSuffix(entry, "/") {
					return Config{}, fmt.Errorf("protected: %q is a glob ending in /, which cannot match; use a directory name or a file glob", entry)
				}
				if _, err := path.Match(strings.ToLower(entry), ""); err != nil {
					return Config{}, fmt.Errorf("protected: %q is not a valid pattern: %w", entry, err)
				}
			}
		}
		cfg.Protected = r.Protected
	}

	if r.Limits != nil {
		if err := applyLimits(&cfg.Limits, r.Limits); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func applyLimits(l *Limits, r *rawLimits) error {
	if r.Rounds != nil {
		if *r.Rounds < 0 {
			return errors.New("limits.rounds: must not be negative")
		}
		l.Rounds = *r.Rounds
	}
	if r.StepTimeout != nil {
		d, err := time.ParseDuration(*r.StepTimeout)
		if err != nil {
			return fmt.Errorf("limits.step-timeout: %w", err)
		}
		if d <= 0 {
			return errors.New("limits.step-timeout: must be positive")
		}
		l.StepTimeout = d
	}
	if r.StepCost != nil {
		if !isPositiveFinite(*r.StepCost) {
			return errors.New("limits.step-cost: must be a positive finite number")
		}
		l.StepCost = *r.StepCost
	}
	if r.StepTurns != nil {
		if *r.StepTurns <= 0 {
			return errors.New("limits.step-turns: must be positive")
		}
		l.StepTurns = *r.StepTurns
	}
	if r.JobCost != nil {
		if !isPositiveFinite(*r.JobCost) {
			return errors.New("limits.job-cost: must be a positive finite number")
		}
		l.JobCost = *r.JobCost
	}
	return nil
}

// ProtectedMatches returns the paths that the factory must not let Bob change.
// Matching ignores case. An entry ending in "/" protects that directory,
// an entry with *, ? or [ is a path.Match glob, and anything else must equal the path.
func (c Config) ProtectedMatches(paths []string) []string {
	patterns := append(append([]string(nil), alwaysProtected...), c.Protected...)
	var hits []string
	for _, p := range paths {
		for _, pat := range patterns {
			if protects(pat, p) {
				hits = append(hits, p)
				break
			}
		}
	}
	return hits
}

func protects(pattern, name string) bool {
	pat := strings.ToLower(strings.TrimPrefix(pattern, "./"))
	name = strings.ToLower(strings.TrimPrefix(name, "./"))
	switch {
	case isGlob(pat):
		ok, _ := path.Match(pat, name)
		return ok
	case strings.HasSuffix(pat, "/"):
		return name == pat || name == strings.TrimSuffix(pat, "/") || strings.HasPrefix(name, pat)
	default:
		return name == pat
	}
}

func isGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func isPositiveFinite(f float64) bool {
	return f > 0 && !math.IsInf(f, 0)
}
