package cli

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

func TestParseProposal(t *testing.T) {
	const object = `{"base":"main","gates":[{"command":"task lint","source":".github/workflows/ci.yml, job \"lint\""}],"protected":[{"path":"Taskfile.yml","why":"defines the gates"}]}`
	want := proposal{
		Base:      "main",
		Gates:     []proposed{{Command: "task lint", Source: `.github/workflows/ci.yml, job "lint"`}},
		Protected: []proposed{{Path: "Taskfile.yml", Why: "defines the gates"}},
	}
	for name, final := range map[string]string{
		"fenced": "I read the Taskfile and the CI workflow {twice}.\n\n```json\n" + object + "\n```\n",
		"bare":   object,
	} {
		got, err := parseProposal(final)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, err, want)
		}
	}
	if p, err := parseProposal(`{"gates":[]}`); err != nil || len(p.Gates) != 0 {
		t.Errorf("no gates: %+v, %v", p, err)
	}
	for final, wantErr := range map[string]string{
		"no json here": "no JSON object",
		`{"gates":[{"command":" ","source":"x"}]}`:                  "gates[0]: command is empty",
		`{"gates":"task lint"}`:                                     "gates",
		`{"gates":[{"command":"x"}],"protected":[{"path":""}]}`:     "protected[0]: path is empty",
		`{"gates":[{"command":"x"}],"protected":[{"path":"a/**"}]}`: "a/**",
		// A plan's Gates section holds a gate on one line, so the reply is asked for again.
		`{"gates":[{"command":"x"},{"command":"go vet ./...\ngo test ./..."}]}`: "gates: 2 has a line break; put a multi-line command in a script",
	} {
		if _, err := parseProposal(final); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%q: err = %v, want one with %q", final, err, wantErr)
		}
	}
}

func TestInitGateRoundTrips(t *testing.T) {
	long := "dir with spaces: and # marks/" + strings.Repeat("long-name-", 12) + ".yml"
	for _, cmd := range []string{`echo "a: b" # x`, `-n`, `it's`, "task lint", " lead", "[x]", "{y}", "*", "&z", "!t", "yes", "null", "1", strings.Repeat("go test ./... ", 20)} {
		text, err := starter(proposal{Gates: []proposed{{Command: cmd, Source: "README.md"}}, Protected: []proposed{{Path: long}}}, "main", "m", "bob", "")
		if err != nil {
			t.Fatalf("%q: %v", cmd, err)
		}
		cfg, err := config.Parse([]byte(text))
		if err != nil || !slices.Equal(cfg.Gates, []string{cmd}) || !slices.Equal(cfg.Protected, []string{long}) {
			t.Errorf("%q: gates = %q, %v\n%s", cmd, cfg.Gates, err, text)
		}
		lines := strings.Split(text, "\n")
		i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "  - ") })
		if i < 1 || lines[i-1] != "  # from README.md" {
			t.Errorf("%q: no source comment on the line above the gate:\n%s", cmd, text)
		}
	}
}

// What the model says of a gate or a path stays in a comment.
func TestInitSourceStaysAComment(t *testing.T) {
	evil := "x\n- evil\r- evil\u2028- evil\u0085- evil\x1b[31m"
	text, err := starter(proposal{
		Gates:     []proposed{{Command: "task lint", Source: evil}},
		Protected: []proposed{{Path: "Taskfile.yml", Why: evil}},
	}, "main", "m", "bob", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil || !slices.Equal(cfg.Gates, []string{"task lint"}) || !slices.Equal(cfg.Protected, []string{"Taskfile.yml"}) {
		t.Errorf("config = %+v, %v\n%s", cfg, err, text)
	}
	for line := range strings.Lines(text) {
		if strings.Contains(line, "evil") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			t.Errorf("not in a comment: %q", line)
		}
	}
	for _, c := range text {
		if c != '\n' && isControl(c) || c == '\u2028' || c == '\u0085' {
			t.Errorf("%q in the file", c)
		}
	}
}

// The starter says what the gates hold a job to: a plan may set aside one that
// is red on the base.
func TestStarterSaysWhatTheGatesHold(t *testing.T) {
	text, err := starter(proposal{Gates: []proposed{{Command: "x"}}}, "main", "m", "bob", repoHeader)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, text, "# A job must make each of these pass, unless its plan sets aside a gate that is\n# red on the base. Each runs in a fresh checkout.\n")
}

func TestStarterWithoutGates(t *testing.T) {
	text, err := starter(proposal{}, "main", "m", "bob", repoHeader)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, text, "gates: []\n", "# No gates were found. Add at least one: a command that exits 0 when the repo is healthy.\n")
	if _, err := config.Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "at least one gate") {
		t.Errorf("err = %v", err)
	}
	// It is only the gates that are missing.
	if _, err := config.Parse([]byte(strings.Replace(text, "gates: []", "gates: [x]", 1))); err != nil {
		t.Error(err)
	}
}

func TestStarterGateway(t *testing.T) {
	t.Setenv("BOB_GATEWAY_URL", "http://gateway.example")
	for profile, want := range map[string]bool{"bob": false, "litellm": true} {
		text, err := starter(proposal{Gates: []proposed{{Command: "x"}}}, "main", "m", profile, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(text, "gateway: { profile: litellm }\n"); got != want || strings.Contains(text, "profile: bob") {
			t.Errorf("%s:\n%s", profile, text)
		}
		cfg, err := config.Parse([]byte(text))
		if err != nil || cfg.Gateway.Profile != profile {
			t.Errorf("%s: %+v, %v", profile, cfg.Gateway, err)
		}
	}
}
