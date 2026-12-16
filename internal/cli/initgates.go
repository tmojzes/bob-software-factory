package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

// proposal is what the gate finder replies: the gates it proposes, the files
// they depend on, and the base, if the repo names one.
type proposal struct {
	Base      string     `json:"base"`
	Gates     []proposed `json:"gates"`
	Protected []proposed `json:"protected"`
}

// proposed is a gate (Command, Source) or a protected path (Path, Why).
type proposed struct {
	Command string `json:"command,omitempty"`
	Source  string `json:"source,omitempty"`
	Path    string `json:"path,omitempty"`
	Why     string `json:"why,omitempty"`
}

// maxComment is how many characters of what the model says of a gate or a
// path are kept in its comment.
const maxComment = 200

// parseProposal reads the first JSON object in the final message, which may
// have prose or a code fence around it. A proposal with no gates is one. Its
// gates and paths must make a valid config.
func parseProposal(final string) (proposal, error) {
	object, ok := firstObject(final)
	if !ok {
		return proposal{}, errors.New("the reply has no JSON object: reply with one JSON object in the shape asked for")
	}
	var p proposal
	if err := json.Unmarshal(object, &p); err != nil {
		return proposal{}, fmt.Errorf("the JSON object is not in the shape asked for: %w", err)
	}
	p.Base = strings.TrimSpace(p.Base)
	if strings.ContainsFunc(p.Base, unicode.IsSpace) {
		return proposal{}, fmt.Errorf("base: %q is not the name of a branch", p.Base)
	}
	for i, g := range p.Gates {
		if strings.TrimSpace(g.Command) == "" {
			return proposal{}, fmt.Errorf("gates[%d]: command is empty", i)
		}
	}
	for i, path := range p.Protected {
		if strings.TrimSpace(path.Path) == "" {
			return proposal{}, fmt.Errorf("protected[%d]: path is empty", i)
		}
		if strings.ContainsFunc(path.Path, unicode.IsControl) {
			return proposal{}, fmt.Errorf("protected[%d]: %q is not a path on one line", i, path.Path)
		}
	}
	// What the file would say, with a stand-in gate if there is none.
	check := p
	if len(check.Gates) == 0 {
		check.Gates = []proposed{{Command: "true"}}
	}
	text, err := starter(check, "main", defaultModel, "bob", "")
	if err != nil {
		return proposal{}, err
	}
	if _, err := config.Parse([]byte(text)); err != nil {
		return proposal{}, err
	}
	return p, nil
}

// firstObject is the first JSON object in text.
func firstObject(text string) (json.RawMessage, bool) {
	for i := strings.IndexByte(text, '{'); i >= 0; {
		var object json.RawMessage
		if json.NewDecoder(strings.NewReader(text[i:])).Decode(&object) == nil {
			return object, true
		}
		next := strings.IndexByte(text[i+1:], '{')
		if next < 0 {
			break
		}
		i += next + 1
	}
	return nil, false
}

// The first line of the file, which says where it counts.
const (
	repoHeader  = "# For the factory. It counts once it is on the base branch at origin.\n"
	localHeader = "# For the factory: your own config for this repo, which it reads instead of the repo's .factory.yml.\n"
)

// noGates is what the file says when there is no gate to propose.
const noGates = "# No gates were found. Add at least one: a command that exits 0 when the repo is healthy.\n"

// starter is the text of the file: header, then the proposed gates, each
// under a comment that says where it came from, the protected paths, and the
// defaults written out. Every agent role is on model. The gateway is only
// named if it is not bob.
func starter(p proposal, base, model, profile, header string) (string, error) {
	defaults, err := initDefaults("")
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	b.WriteString(header)
	fmt.Fprintf(&b, "base: %s\n", yamlScalar(base))
	b.WriteString("# A job must make each of these pass, unless its plan sets aside a gate that is\n# red on the base. Each runs in a fresh checkout.\n")
	if len(p.Gates) == 0 {
		b.WriteString(noGates + "gates: []\n")
	} else {
		b.WriteString("# A model proposed them from reading the repo. None was run.\ngates:\n")
	}
	for _, g := range p.Gates {
		value, err := yaml.Marshal(g.Command)
		if err != nil {
			return "", err
		}
		if source := comment(g.Source); source != "" {
			fmt.Fprintf(&b, "  # from %s\n", source)
		}
		fmt.Fprintf(&b, "  - %s", value)
	}
	reviewers, err := inline(defaults.Reviewers)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "reviewers: %s\nmodels: %s\n", reviewers, modelsBlock(model))
	if profile != "bob" {
		fmt.Fprintf(&b, "gateway: { profile: %s }\n", yamlScalar(profile))
	}
	l := defaults.Limits
	// 45m0s is 45m.
	timeout := strings.TrimSuffix(l.StepTimeout.String(), "m0s")
	if timeout != l.StepTimeout.String() {
		timeout += "m"
	}
	fmt.Fprintf(&b, "limits: { workers: %d, stall-passes: %d, step-timeout: %s, step-turns: %d }\n", l.Workers, l.StallPasses, timeout, l.StepTurns)
	b.WriteString("# A job changes these only if its plan allows it. .factory.yml, .factory/ and .github/workflows/ are always protected.\n")
	paths := make([]string, len(p.Protected))
	for i, path := range p.Protected {
		paths[i] = path.Path
		if why := comment(path.Why); why != "" {
			fmt.Fprintf(&b, "# %s: %s\n", comment(path.Path), why)
		}
	}
	protected, err := inline(paths)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "protected: %s\n", protected)
	return b.String(), nil
}

// comment is text the model wrote, as it can be in a comment: on one line,
// with nothing that is not shown.
func comment(text string) string {
	return clip(plainLine(clean(text)), maxComment)
}

// modelsBlock is the YAML of a models line with this model for the manager
// and the worker. The reviewer takes the manager's.
func modelsBlock(model string) string {
	return fmt.Sprintf("{ manager: %s, worker: %s }", yamlScalar(model), yamlScalar(model))
}

// yamlScalar quotes s so that it reads as itself in YAML.
func yamlScalar(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimSpace(string(b))
}

// inline is a YAML list on one line.
func inline(values []string) (string, error) {
	items := make([]string, len(values))
	for i, v := range values {
		text, err := yaml.Marshal([]string{v})
		if err != nil {
			return "", err
		}
		items[i] = strings.TrimPrefix(strings.TrimSpace(string(text)), "- ")
	}
	return "[" + strings.Join(items, ", ") + "]", nil
}
