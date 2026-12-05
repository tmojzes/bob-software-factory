// Package config parses the per-repo .factory.yml file.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/gateway"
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

// Limits bound a job. Token figures are the gateway's reported tokens.
type Limits struct {
	Rounds      int
	StepTimeout time.Duration
	StepTokens  int64
	StepTurns   int
	JobTokens   int64
}

// Gateway is where the runtime sends its requests. Its zero value means the
// bob profile and that profile's own defaults; parse applies them, and
// Base may also come from BOB_GATEWAY_URL for a profile that has none.
type Gateway struct {
	Profile   string
	Base      string
	UserAgent string
}

// Models names the model of each agent role. Builder and Reviewer are
// required. SpecWriter and Tester default to Reviewer.
type Models struct {
	Builder    string
	Reviewer   string
	SpecWriter string
	Tester     string
}

// Config is a validated .factory.yml with defaults applied.
type Config struct {
	Language    string
	Base        string
	Checks      []string
	Reviewers   []string
	Protected   []string
	Gateway     Gateway
	Models      Models
	AutoPublish bool
	Limits      Limits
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
	defaultLimits = Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepTokens: 400000, StepTurns: 200, JobTokens: 2000000}
	// defaultGateway is the bob profile with its own base. It is what a config
	// that says nothing about a gateway uses.
	defaultGateway = Gateway{Profile: "bob", Base: gatewayBase("bob")}
	reviewerName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// gatewayURLVariable is the environment variable that supplies a gateway's
// base when the config does not and the profile has no default of its own.
const gatewayURLVariable = "BOB_GATEWAY_URL"

// gatewayBase is a profile's default base, or "" for a profile that has none.
func gatewayBase(name string) string {
	p, _ := gateway.ProfileByName(name)
	return p.Base
}

// raw mirrors the file. Limit fields are pointers or nodes, so an explicit
// zero differs from absent.
type raw struct {
	Language    string      `yaml:"language"`
	Base        string      `yaml:"base"`
	Checks      []string    `yaml:"checks"`
	Reviewers   []string    `yaml:"reviewers"`
	Protected   []string    `yaml:"protected"`
	Gateway     *rawGateway `yaml:"gateway"`
	Models      *rawModels  `yaml:"models"`
	AutoPublish *bool       `yaml:"auto-publish"`
	Limits      *rawLimits  `yaml:"limits"`
}

type rawGateway struct {
	Profile   *string `yaml:"profile"`
	Base      *string `yaml:"base"`
	UserAgent *string `yaml:"user_agent"`
}

type rawModels struct {
	Builder    *string `yaml:"builder"`
	Reviewer   *string `yaml:"reviewer"`
	SpecWriter *string `yaml:"spec-writer"`
	Tester     *string `yaml:"tester"`
}

type rawLimits struct {
	Rounds      *int      `yaml:"rounds"`
	StepTimeout *string   `yaml:"step-timeout"`
	StepTokens  yaml.Node `yaml:"step-tokens"`
	StepTurns   *int      `yaml:"step-turns"`
	JobTokens   yaml.Node `yaml:"job-tokens"`
	// The Bobcoin limits are gone; the reader names what replaced them.
	StepCost yaml.Node `yaml:"step-cost"`
	JobCost  yaml.Node `yaml:"job-cost"`
}

// Unlimited is what `unlimited` gives step-tokens and job-tokens: a cap that
// no job comes near. It is finite, so it can be saved and given to the runtime
// as a number; zero must never stand for a limit a mistyped entry forgot.
const Unlimited = 1e9

// tokens reads a token limit: a positive whole number, or the word unlimited.
func tokens(n *yaml.Node, name string) (int64, error) {
	if n.Kind == yaml.ScalarNode && n.Tag == "!!str" && n.Value == "unlimited" {
		return Unlimited, nil
	}
	var v int64
	if n.Kind != yaml.ScalarNode || n.Tag != "!!int" || n.Decode(&v) != nil || v <= 0 {
		return 0, fmt.Errorf("limits.%s: must be a positive whole number or unlimited", name)
	}
	return min(v, int64(Unlimited)), nil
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
		Gateway:   defaultGateway,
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

	if err := applyGateway(&cfg.Gateway, r.Gateway); err != nil {
		return Config{}, nil, err
	}
	if r.AutoPublish != nil {
		cfg.AutoPublish = *r.AutoPublish
	}
	if r.Limits != nil {
		if err := applyLimits(&cfg.Limits, r.Limits); err != nil {
			return Config{}, nil, err
		}
	}
	if err := applyModels(&cfg.Models, r.Models); err != nil {
		return Config{}, nil, err
	}
	return cfg, nil, nil
}

// applyGateway resolves the gateway block. A profile's own base is the
// default; a profile without one, such as litellm, takes gateway.base or
// BOB_GATEWAY_URL.
func applyGateway(g *Gateway, r *rawGateway) error {
	profile := g.Profile
	if r != nil && r.Profile != nil {
		profile = *r.Profile
	}
	p, ok := gateway.ProfileByName(profile)
	if !ok {
		return fmt.Errorf("gateway.profile: %q is not one the factory knows (bob, litellm)", profile)
	}
	base := p.Base
	if r != nil && r.Base != nil {
		if *r.Base == "" {
			return errors.New("gateway.base: must not be empty")
		}
		base = *r.Base
	}
	if base == "" {
		base = os.Getenv(gatewayURLVariable)
	}
	if base == "" {
		return fmt.Errorf("gateway.base: the %s profile has no default base: set gateway.base or %s", p.Name, gatewayURLVariable)
	}
	g.Profile, g.Base = p.Name, base
	if r != nil && r.UserAgent != nil {
		g.UserAgent = *r.UserAgent
	}
	return nil
}

// applyModels requires builder and reviewer, and defaults the other roles to
// the reviewer's model.
func applyModels(m *Models, r *rawModels) error {
	if r == nil || r.Builder == nil || *r.Builder == "" || r.Reviewer == nil || *r.Reviewer == "" {
		return errors.New("models.builder and models.reviewer: both are required")
	}
	*m = Models{Builder: *r.Builder, Reviewer: *r.Reviewer, SpecWriter: *r.Reviewer, Tester: *r.Reviewer}
	if r.SpecWriter != nil {
		if *r.SpecWriter == "" {
			return errors.New("models.spec-writer: must not be empty")
		}
		m.SpecWriter = *r.SpecWriter
	}
	if r.Tester != nil {
		if *r.Tester == "" {
			return errors.New("models.tester: must not be empty")
		}
		m.Tester = *r.Tester
	}
	return nil
}

func applyLimits(l *Limits, r *rawLimits) error {
	for _, old := range []struct {
		node      yaml.Node
		name, now string
	}{
		{r.StepCost, "step-cost", "step-tokens"},
		{r.JobCost, "job-cost", "job-tokens"},
	} {
		if old.node.Kind != 0 {
			return fmt.Errorf("limits.%s: was a Bobcoin limit, which the gateway does not report; use limits.%s", old.name, old.now)
		}
	}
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
	if r.StepTokens.Kind != 0 {
		v, err := tokens(&r.StepTokens, "step-tokens")
		if err != nil {
			return err
		}
		l.StepTokens = v
	}
	if r.StepTurns != nil {
		if *r.StepTurns <= 0 {
			return errors.New("limits.step-turns: must be positive")
		}
		l.StepTurns = *r.StepTurns
	}
	if r.JobTokens.Kind != 0 {
		v, err := tokens(&r.JobTokens, "job-tokens")
		if err != nil {
			return err
		}
		l.JobTokens = v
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
	patterns := WithAlwaysProtected(c.Protected)
	var hits []string
	for _, p := range paths {
		if Matches(patterns, p) {
			hits = append(hits, p)
		}
	}
	return hits
}

// WithAlwaysProtected returns protected with the paths that are protected
// whatever the file says in front of them. The engine's check and the tools a
// step runs use the same list, so a config that lists its own protected paths
// cannot open .factory.yml or .factory/ to a builder.
func WithAlwaysProtected(protected []string) []string {
	out := make([]string, 0, len(alwaysProtected)+len(protected))
	out = append(out, alwaysProtected...)
	return append(out, protected...)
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
