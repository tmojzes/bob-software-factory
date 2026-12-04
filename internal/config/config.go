// Package config parses the per-repo .factory.yml file.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Filename is the per-repo config file the factory reads from the target repo.
const Filename = ".factory.yml"

// LocalFile is the config file in the owner's local config directory of a
// repo, and LocalReviewers the directory of reviewer files next to it.
const (
	LocalFile      = "factory.yml"
	LocalReviewers = "reviewers"
)

// The languages a config can name.
const (
	Go         = "go"
	JavaScript = "javascript"
)

// languages are all of them.
var languages = []string{Go, JavaScript}

// Known tells whether a config can name the language.
func Known(language string) bool { return slices.Contains(languages, language) }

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
	Language  string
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
	// defaultProtected are the files that decide what the checks of a
	// language do. package.json and the lockfiles are not among them, so that
	// a job can change the dependencies. What the package managers read can
	// run code even when the install runs no lifecycle scripts. A JavaScript
	// tool may prefer a config with another extension, or in a subdirectory,
	// so those are patterns.
	defaultProtected = map[string][]string{
		Go: {".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml"},
		JavaScript: {".factory.yml", ".factory/", ".npmrc", ".yarnrc", ".yarnrc.yml", ".yarn/releases/", ".yarn/plugins/",
			".pnpmfile.*", "pnpm-workspace.yaml",
			"**/eslint.config.*", "**/.eslintrc*", "**/.eslintignore", "**/vitest.config.*", "**/vitest.workspace.*",
			"**/vite.config.*", "**/jest.config.*", "**/.mocharc*",
			// pnpm and Yarn may keep a committed tool where the checks run it.
			"node_modules/"},
	}
	defaultLimits = Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepCost: 5, StepTurns: 200, JobCost: 20}
	reviewerName  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// raw mirrors the file. Limit fields are pointers or nodes, so an explicit
// zero differs from absent.
type raw struct {
	Language  string     `yaml:"language"`
	Base      string     `yaml:"base"`
	Checks    []string   `yaml:"checks"`
	Reviewers []string   `yaml:"reviewers"`
	Protected []string   `yaml:"protected"`
	Limits    *rawLimits `yaml:"limits"`
}

type rawLimits struct {
	Rounds      *int      `yaml:"rounds"`
	StepTimeout *string   `yaml:"step-timeout"`
	StepCost    yaml.Node `yaml:"step-cost"`
	StepTurns   *int      `yaml:"step-turns"`
	JobCost     yaml.Node `yaml:"job-cost"`
}

// Unlimited is what `unlimited` gives step-cost and job-cost: a cap that no
// job comes near. It is finite, so it can be saved and given to Bob as a
// number; Bob reads 0 as no cap, which a mistyped limit must never become.
const Unlimited = 1e9

// cost reads a cost limit: a positive finite number, or the word unlimited.
func cost(n *yaml.Node, name string) (float64, error) {
	if n.Kind == yaml.ScalarNode && n.Tag == "!!str" && n.Value == "unlimited" {
		return Unlimited, nil
	}
	var f float64
	if n.Kind != yaml.ScalarNode || (n.Tag != "!!int" && n.Tag != "!!float") || n.Decode(&f) != nil || !isPositiveFinite(f) {
		return 0, fmt.Errorf("limits.%s: must be a positive finite number or unlimited", name)
	}
	return min(f, Unlimited), nil
}

// DefaultProtected is what a config of the language protects if it does not
// say. It is nil for a language that is not known.
func DefaultProtected(language string) []string {
	return append([]string(nil), defaultProtected[language]...)
}

// Parse decodes and validates a .factory.yml. Unknown keys are errors.
func Parse(data []byte) (Config, error) {
	cfg, decodeErr, err := parse(data)
	if decodeErr != nil {
		return Config{}, fmt.Errorf("%s: %w", Filename, decodeErr)
	}
	return cfg, err
}

// ParseFile is Parse for the file at path. Each error names that file, and
// no other.
func ParseFile(path string, data []byte) (Config, error) {
	cfg, decodeErr, err := parse(data)
	if err := cmp.Or(decodeErr, err); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// parse is Parse. decodeErr is an error of the YAML, and err one of what it
// says.
func parse(data []byte) (cfg Config, decodeErr, err error) {
	var r raw
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		if unquotedAnyDepth.Match(data) {
			err = fmt.Errorf("%w (quote an entry that starts with %s, as in \"%seslint.config.*\")", err, anyDepth, anyDepth)
		}
		return Config{}, err, nil
	}

	if !Known(r.Language) {
		what := "language is missing"
		if r.Language != "" {
			what = fmt.Sprintf("language: %q is not one the factory knows", r.Language)
		}
		return Config{}, nil, fmt.Errorf("%s: add language: %s or language: %s", what, Go, JavaScript)
	}
	cfg = Config{
		Language:  r.Language,
		Base:      "main",
		Reviewers: append([]string(nil), defaultReviewers...),
		Protected: DefaultProtected(r.Language),
		Limits:    defaultLimits,
	}
	if r.Base != "" {
		cfg.Base = r.Base
	}
	if len(r.Checks) == 0 {
		return Config{}, nil, errors.New("checks: at least one check is required")
	}
	cfg.Checks = r.Checks

	if r.Reviewers != nil {
		if len(r.Reviewers) == 0 {
			return Config{}, nil, errors.New("reviewers: at least one reviewer is required")
		}
		for _, name := range r.Reviewers {
			if !reviewerName.MatchString(name) {
				return Config{}, nil, fmt.Errorf("reviewers: %q must match %s", name, reviewerName)
			}
		}
		cfg.Reviewers = r.Reviewers
	}

	if r.Protected != nil {
		for _, entry := range r.Protected {
			// As protects reads it.
			trimmed := strings.TrimPrefix(entry, "./")
			name, ok := strings.CutPrefix(trimmed, anyDepth)
			if strings.Contains(name, "**") {
				return Config{}, nil, fmt.Errorf("protected: %q has ** where only %s at the start means any depth", entry, anyDepth)
			}
			if ok {
				if name == "" || strings.Contains(name, "/") {
					return Config{}, nil, fmt.Errorf("protected: %q must be %s and a file name, which is matched at any depth", entry, anyDepth)
				}
				if _, err := path.Match(strings.ToLower(name), ""); err != nil {
					return Config{}, nil, fmt.Errorf("protected: %q is not a valid pattern: %w", entry, err)
				}
				continue
			}
			if isGlob(entry) {
				if strings.HasSuffix(entry, "/") {
					return Config{}, nil, fmt.Errorf("protected: %q is a glob ending in /, which cannot match; use a directory name or a file glob", entry)
				}
				if _, err := path.Match(strings.ToLower(entry), ""); err != nil {
					return Config{}, nil, fmt.Errorf("protected: %q is not a valid pattern: %w", entry, err)
				}
			}
		}
		cfg.Protected = r.Protected
	}

	if r.Limits != nil {
		if err := applyLimits(&cfg.Limits, r.Limits); err != nil {
			return Config{}, nil, err
		}
	}
	return cfg, nil, nil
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
	if r.StepCost.Kind != 0 {
		c, err := cost(&r.StepCost, "step-cost")
		if err != nil {
			return err
		}
		l.StepCost = c
	}
	if r.StepTurns != nil {
		if *r.StepTurns <= 0 {
			return errors.New("limits.step-turns: must be positive")
		}
		l.StepTurns = *r.StepTurns
	}
	if r.JobCost.Kind != 0 {
		c, err := cost(&r.JobCost, "job-cost")
		if err != nil {
			return err
		}
		l.JobCost = c
	}
	return nil
}

// anyDepth starts an entry that matches the name of a file in any directory.
const anyDepth = "**/"

// unquotedAnyDepth finds a list item that starts with **/ unquoted, which YAML
// reads as an alias.
var unquotedAnyDepth = regexp.MustCompile(`(?m)(\[|,|^\s*-)\s*\*\*/`)

// ProtectedMatches returns the paths that the factory must not let Bob change.
// Matching ignores case. An entry starting with "**/" is a path.Match glob of
// the base name, at any depth. An entry ending in "/" protects that directory,
// an entry with *, ? or [ is a path.Match glob, and anything else must equal the path.
func (c Config) ProtectedMatches(paths []string) []string {
	patterns := append(append([]string(nil), alwaysProtected...), c.Protected...)
	var hits []string
	for _, p := range paths {
		if Matches(patterns, p) {
			hits = append(hits, p)
		}
	}
	return hits
}

// Matches reports whether path is protected by any of the patterns.
// Matching ignores case. An entry starting with "**/" is a path.Match glob of
// the base name, at any depth. An entry ending in "/" protects that directory,
// an entry with *, ? or [ is a path.Match glob, and anything else must equal the path.
func Matches(protected []string, path string) bool {
	for _, pat := range protected {
		if protects(pat, path) {
			return true
		}
	}
	return false
}

func protects(pattern, name string) bool {
	pat := strings.ToLower(strings.TrimPrefix(pattern, "./"))
	name = strings.ToLower(strings.TrimPrefix(name, "./"))
	if base, ok := strings.CutPrefix(pat, anyDepth); ok {
		ok, _ := path.Match(base, path.Base(name))
		return ok
	}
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
