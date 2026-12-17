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

// Limits bound a run and its jobs. Tokens are counted but never limited.
type Limits struct {
	// Tasks is how many jobs one run works on at once.
	Tasks int
	// Workers caps the pieces of one pass, and StallPasses is how many passes
	// in a row without progress make a job stuck.
	Workers     int
	StallPasses int
	StepTimeout time.Duration
	StepTurns   int
}

// Gateway is where the runtime sends its requests. Its zero value means the
// bob profile and that profile's own defaults; parse applies them, and
// Base may also come from BOB_GATEWAY_URL for a profile that has none.
type Gateway struct {
	Profile   string
	Base      string
	UserAgent string
}

// Models names the model of each agent role. Manager and Worker are
// required. Reviewer defaults to Manager.
type Models struct {
	Manager  string
	Worker   string
	Reviewer string
}

// Config is a validated .factory.yml with defaults applied.
type Config struct {
	Base        string
	Gates       []string
	Reviewers   []string
	Protected   []string
	Gateway     Gateway
	Models      Models
	AutoPublish bool
	Limits      Limits
}

// alwaysProtected applies in any repo, and whatever the file lists. The
// config's protected list adds to it.
var alwaysProtected = []string{".factory.yml", ".factory/", ".github/workflows/"}

var (
	defaultReviewers = []string{"spec", "concurrency", "security"}
	defaultLimits    = Limits{Tasks: 3, Workers: 4, StallPasses: 3, StepTimeout: 45 * time.Minute, StepTurns: 200}
	// defaultGateway is the bob profile with its own base. It is what a config
	// that says nothing about a gateway uses.
	defaultGateway = Gateway{Profile: "bob", Base: gatewayBase("bob")}
	reviewerName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// GatewayURLVariable is the environment variable that supplies a gateway's
// base when the config does not and the profile has no default of its own.
const GatewayURLVariable = "BOB_GATEWAY_URL"

// gatewayBase is a profile's default base, or "" for a profile that has none.
func gatewayBase(name string) string {
	p, _ := gateway.ProfileByName(name)
	return p.Base
}

// raw mirrors the file. Limit fields are pointers or nodes, so an explicit
// zero differs from absent. Language and Checks are read only to say that
// they are gone.
type raw struct {
	Language    yaml.Node   `yaml:"language"`
	Base        string      `yaml:"base"`
	Checks      yaml.Node   `yaml:"checks"`
	Gates       []string    `yaml:"gates"`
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
	Manager  *string `yaml:"manager"`
	Worker   *string `yaml:"worker"`
	Reviewer *string `yaml:"reviewer"`
	// The roles of an older factory. They are read only to say so.
	Builder    yaml.Node `yaml:"builder"`
	SpecWriter yaml.Node `yaml:"spec-writer"`
	Tester     yaml.Node `yaml:"tester"`
}

type rawLimits struct {
	Tasks       *int    `yaml:"tasks"`
	Workers     *int    `yaml:"workers"`
	StallPasses *int    `yaml:"stall-passes"`
	StepTimeout *string `yaml:"step-timeout"`
	StepTurns   *int    `yaml:"step-turns"`
	// The token and Bobcoin limits are gone. They are read only to say so.
	StepTokens yaml.Node `yaml:"step-tokens"`
	JobTokens  yaml.Node `yaml:"job-tokens"`
	StepCost   yaml.Node `yaml:"step-cost"`
	JobCost    yaml.Node `yaml:"job-cost"`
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

	if old := oldKeys(r); len(old) > 0 {
		return Config{}, nil, errors.New("the config is from an older factory, change: " + strings.Join(old, "; "))
	}
	cfg = Config{
		Base:      "main",
		Reviewers: append([]string(nil), defaultReviewers...),
		Gateway:   defaultGateway,
		Limits:    defaultLimits,
	}
	if r.Base != "" {
		cfg.Base = r.Base
	}
	if len(r.Gates) == 0 {
		return Config{}, nil, errors.New("gates: at least one gate is required")
	}
	if err := checkGates(r.Gates); err != nil {
		return Config{}, nil, err
	}
	cfg.Gates = r.Gates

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
			if err := CheckProtectedEntry(entry); err != nil {
				return Config{}, nil, fmt.Errorf("protected: %w", err)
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

// checkGates refuses a gate that checks nothing, and one on more than one
// line, which a plan's Gates section could not hold as it is.
func checkGates(gates []string) error {
	for i, g := range gates {
		switch {
		case strings.TrimSpace(g) == "":
			return fmt.Errorf("gates: %d is empty", i+1)
		case strings.ContainsAny(g, "\n\r"):
			return fmt.Errorf("gates: %d has a line break; put a multi-line command in a script", i+1)
		}
	}
	return nil
}

// CheckProtectedEntry reports why entry is not a valid protected entry: an
// exact path, a directory, a glob, or a name at any depth with **/ before it.
// A plan's Gate files use the same entries, so the message does not name the
// config's key.
func CheckProtectedEntry(entry string) error {
	// As protects reads it.
	trimmed := strings.TrimPrefix(entry, "./")
	name, ok := strings.CutPrefix(trimmed, anyDepth)
	if strings.Contains(name, "**") {
		return fmt.Errorf("%q has ** where only %s at the start means any depth", entry, anyDepth)
	}
	if ok {
		if name == "" || strings.Contains(name, "/") {
			return fmt.Errorf("%q must be %s and a file name, which is matched at any depth", entry, anyDepth)
		}
		if _, err := path.Match(strings.ToLower(name), ""); err != nil {
			return fmt.Errorf("%q is not a valid pattern: %w", entry, err)
		}
		return nil
	}
	if isGlob(entry) {
		if strings.HasSuffix(entry, "/") {
			return fmt.Errorf("%q is a glob ending in /, which cannot match; use a directory name or a file glob", entry)
		}
		if _, err := path.Match(strings.ToLower(entry), ""); err != nil {
			return fmt.Errorf("%q is not a valid pattern: %w", entry, err)
		}
	}
	return nil
}

// oldKeys says what to change for each key that an older factory wrote, in
// the order the file would have them. Made as they say, the changes give a
// config that is valid, or one that is refused for another reason.
func oldKeys(r raw) []string {
	var out []string
	for _, old := range []struct {
		node yaml.Node
		fix  string
	}{
		{r.Language, "language: remove it; the factory works on any repo"},
		{r.Checks, "checks: rename it to gates"},
	} {
		if old.node.Kind != 0 {
			out = append(out, old.fix)
		}
	}
	if m := r.Models; m != nil {
		for _, old := range []struct {
			node yaml.Node
			fix  string
		}{
			{m.Builder, "models.builder: rename it to models.worker"},
			{m.SpecWriter, "models.spec-writer: remove it; plans are written on models.manager"},
			{m.Tester, "models.tester: remove it; failed gates are read on models.manager"},
		} {
			if old.node.Kind != 0 {
				out = append(out, old.fix)
			}
		}
	}
	var limits []string
	if l := r.Limits; l != nil {
		for _, old := range []struct {
			node yaml.Node
			name string
		}{
			{l.StepTokens, "step-tokens"},
			{l.JobTokens, "job-tokens"},
			{l.StepCost, "step-cost"},
			{l.JobCost, "job-cost"},
		} {
			if old.node.Kind != 0 {
				limits = append(limits, "limits."+old.name+": remove it; the factory has no token limits")
			}
		}
	}
	// An older factory had no manager.
	if len(out)+len(limits) > 0 && (r.Models == nil || r.Models.Manager == nil) {
		out = append(out, "models.manager: add it; it writes the plans and reads failed gates "+
			"(models.reviewer's model did that before, unless models.spec-writer or models.tester named another)")
	}
	out = append(out, limits...)
	if paths := oldProtected[r.Language.Value]; r.Language.Kind == yaml.ScalarNode && paths != nil && r.Protected == nil {
		out = append(out, fmt.Sprintf("protected: add %s to keep what language: %s protected", flowList(paths), r.Language.Value))
	}
	return out
}

// oldProtected is what an older factory protected for a language, when the
// config had no protected list, but for what is always protected. It is
// only for saying so.
var oldProtected = map[string][]string{
	"go": {"Taskfile.yml", ".golangci.yml"},
	"javascript": {".npmrc", ".yarnrc", ".yarnrc.yml", ".yarn/releases/", ".yarn/plugins/",
		".pnpmfile.*", "pnpm-workspace.yaml",
		"**/eslint.config.*", "**/.eslintrc*", "**/.eslintignore", "**/vitest.config.*", "**/vitest.workspace.*",
		"**/vite.config.*", "**/jest.config.*", "**/.mocharc*",
		"node_modules/"},
}

// flowList is a YAML list on one line, each entry quoted if it has to be.
func flowList(values []string) string {
	items := make([]string, len(values))
	for i, v := range values {
		text, err := yaml.Marshal([]string{v})
		if err != nil {
			text = []byte(fmt.Sprintf("- %q", v))
		}
		items[i] = strings.TrimPrefix(strings.TrimSpace(string(text)), "- ")
	}
	return "[" + strings.Join(items, ", ") + "]"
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
		base = os.Getenv(GatewayURLVariable)
	}
	if base == "" {
		return fmt.Errorf("gateway.base: the %s profile has no default base: set gateway.base or %s", p.Name, GatewayURLVariable)
	}
	g.Profile, g.Base = p.Name, base
	if r != nil && r.UserAgent != nil {
		g.UserAgent = *r.UserAgent
	}
	return nil
}

// applyModels requires manager and worker, and defaults the reviewer to the
// manager's model.
func applyModels(m *Models, r *rawModels) error {
	if r == nil || r.Manager == nil || *r.Manager == "" || r.Worker == nil || *r.Worker == "" {
		return errors.New("models.manager and models.worker: both are required")
	}
	*m = Models{Manager: *r.Manager, Worker: *r.Worker, Reviewer: *r.Manager}
	if r.Reviewer != nil {
		if *r.Reviewer == "" {
			return errors.New("models.reviewer: must not be empty")
		}
		m.Reviewer = *r.Reviewer
	}
	return nil
}

func applyLimits(l *Limits, r *rawLimits) error {
	if r.Tasks != nil {
		if *r.Tasks < 1 {
			return errors.New("limits.tasks: must be at least 1")
		}
		l.Tasks = *r.Tasks
	}
	if r.Workers != nil {
		if *r.Workers < 1 {
			return errors.New("limits.workers: must be at least 1")
		}
		l.Workers = *r.Workers
	}
	if r.StallPasses != nil {
		if *r.StallPasses < 1 {
			return errors.New("limits.stall-passes: must be at least 1")
		}
		l.StallPasses = *r.StallPasses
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
	if r.StepTurns != nil {
		if *r.StepTurns <= 0 {
			return errors.New("limits.step-turns: must be positive")
		}
		l.StepTurns = *r.StepTurns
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
// cannot open .factory.yml, .factory/ or .github/workflows/ to a worker.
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
