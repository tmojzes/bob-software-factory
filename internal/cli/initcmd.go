package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
)

// defaultModel is the model of every agent role that the starter config names,
// unless init is given another. It is the shell's own model, which is the one
// the gateway is known to serve.
const defaultModel = "premium-shell"

var (
	// taskfiles are the names that a Taskfile may have.
	taskfiles = []string{"Taskfile.yml", "Taskfile.yaml", "taskfile.yml"}
	// usefulTasks are the tasks that are suggested as checks, in this order.
	usefulTasks = []string{"build", "test", "lint", "vuln"}
	// linterConfigs are the names that a golangci-lint configuration may have.
	linterConfigs = []string{".golangci.yml", ".golangci.yaml", ".golangci.toml", ".golangci.json"}
	// plainChecks are suggested if there are no such tasks.
	plainChecks = []string{"go build ./...", "go test -race ./...", "go vet ./..."}
)

const (
	// maxReason is how many characters of why a check fails are shown.
	maxReason = 200
	// maxLastLine is how much of the end of a check's output is read for that.
	maxLastLine = 8 << 10
)

// tried is a suggested check, and how it fails, or "": status for the file,
// and failure, with the last line of the output, for the terminal only, since
// that line may hold a path of the owner's or a secret. untried is a check
// that was not run, since one it needs failed.
type tried struct {
	command, status, failure string
	untried                  bool
}

// init writes a .factory.yml with the checks that pass today, or with --local
// the owner's own config for the repo. It only writes that file, and commits
// nothing. What the checks change is told.
func (a *app) init(ctx context.Context, _ []string) error {
	owner, err := here(ctx)
	if err != nil {
		return err
	}
	path, header, mode := filepath.Join(owner.Dir, config.Filename), repoHeader, fs.FileMode(0o644)
	if a.local {
		a.stopped = "stopped: no local config was written"
		id, err := owner.RepoID(ctx)
		if err != nil {
			return err
		}
		dir, err := localConfigDir(id)
		if err != nil {
			return err
		}
		path, header, mode = filepath.Join(dir, config.LocalFile), localHeader, 0o600
		a.stopped = fmt.Sprintf("stopped: no local config was written to %s", path)
	}
	if _, err := os.Lstat(path); err == nil {
		return alreadyThere(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	base, err := owner.LikelyBase(ctx)
	if err != nil {
		return err
	}
	language := a.language
	if language == "" {
		if language, err = detectLanguage(owner.Dir); err != nil {
			return err
		}
	}
	cfg, err := defaults(language, cmp.Or(a.model, defaultModel))
	if err != nil {
		return err
	}
	cfg.Base = base
	var commands, notes []string
	var needsFirst func(string) bool
	if language == config.JavaScript {
		if commands, notes, err = suggestJavaScript(owner.Dir); err != nil {
			return err
		}
		needsFirst = needsInstall
	} else {
		taskfile, suggested, err := suggest(owner.Dir)
		if err != nil {
			return err
		}
		commands = suggested
		cfg.Protected = append(cfg.Protected, unprotected(owner.Dir, taskfile, cfg)...)
	}
	for _, note := range notes {
		a.stdout.printf("%s\n", note)
	}

	results, err := a.try(ctx, owner, commands, cfg.Limits.StepTimeout, needsFirst)
	if err != nil {
		return err
	}
	passed := slices.DeleteFunc(slices.Clone(results), func(t tried) bool { return t.failure != "" })
	text, err := starter(cfg, results, header)
	if err != nil {
		return err
	}
	if len(passed) > 0 {
		if _, err := config.Parse([]byte(text)); err != nil {
			return fmt.Errorf("%s would not be valid: %w", path, err)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a.local {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
	}
	if err := writeNew(path, text, mode); err != nil {
		return err
	}
	if a.local {
		a.stdout.printf("wrote %s\nIt is outside the repo, so nothing needs committing. As long as it is there, the factory reads it instead of the repo's .factory.yml.\n", path)
	} else {
		a.stdout.printf("wrote %s\nIt counts once it is committed and pushed to %s: the factory reads it from origin/%s.\n", path, base, base)
		if local := localConfigPath(ctx, owner); local != "" {
			a.stdout.printf("%s is used instead, while it exists.\n", local)
		}
	}
	if len(passed) == 0 {
		return fmt.Errorf("no check passes today, so the list in %s is empty and `factory run` would refuse it: make one pass and add it", path)
	}
	return nil
}

// localConfigPath is the owner's local config for the repo, if there is one.
func localConfigPath(ctx context.Context, owner gitx.Owner) string {
	id, err := owner.RepoID(ctx)
	if err != nil {
		return ""
	}
	dir, err := localConfigDir(id)
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, config.LocalFile)
	if _, err := os.Lstat(path); err != nil {
		return ""
	}
	return path
}

func alreadyThere(path string) error {
	return fmt.Errorf("%s exists already, and is not overwritten", path)
}

// suggest returns the checks to try, and the Taskfile of the repo, if any.
func suggest(dir string) (taskfile string, commands []string, err error) {
	for _, name := range taskfiles {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		var file struct{ Tasks map[string]yaml.Node }
		if err := yaml.Unmarshal(data, &file); err != nil {
			return "", nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, task := range usefulTasks {
			if _, ok := file.Tasks[task]; ok {
				commands = append(commands, "task "+task)
			}
		}
		if len(commands) == 0 {
			commands = plainChecks
		}
		return name, commands, nil
	}
	return "", plainChecks, nil
}

// defaults is the config of a file in the language that has nothing but checks,
// with every agent role on model.
func defaults(language, model string) (config.Config, error) {
	return config.Parse([]byte("language: " + language + "\nchecks: [x]\nmodels: " + modelsBlock(model, model) + "\n"))
}

// modelsBlock is the YAML of a models line with these models.
func modelsBlock(builder, reviewer string) string {
	return fmt.Sprintf("{ builder: %s, reviewer: %s }", yamlScalar(builder), yamlScalar(reviewer))
}

// yamlScalar quotes s so that it reads as itself in YAML.
func yamlScalar(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimSpace(string(b))
}

// unprotected are files of the repo that decide what its checks do, under names
// that are not among the protected ones.
func unprotected(dir, taskfile string, cfg config.Config) (names []string) {
	for _, name := range slices.Concat([]string{taskfile}, linterConfigs) {
		if _, err := os.Stat(filepath.Join(dir, name)); name != "" && err == nil && len(cfg.ProtectedMatches([]string{name})) == 0 {
			names = append(names, name)
		}
	}
	return names
}

// try runs each check once in the owner's working tree, as the factory would.
// If the first check fails, those that needsFirst says need it are not run:
// with what an earlier install left, they could pass here and fail in every
// fresh checkout.
func (a *app) try(ctx context.Context, owner gitx.Owner, commands []string, timeout time.Duration, needsFirst func(string) bool) (results []tried, err error) {
	before, err := owner.Status(ctx)
	if err != nil {
		return nil, err
	}
	// Also if it was cancelled.
	defer func() { err = errors.Join(err, a.tellChanges(context.WithoutCancel(ctx), owner, before)) }()
	logs, err := os.MkdirTemp("", "factory-init-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(logs) }()

	for i, command := range commands {
		if i > 0 && needsFirst != nil && results[0].failure != "" && needsFirst(command) {
			results = append(results, tried{command: command, status: "not tried: needs the install", failure: "not tried", untried: true})
			a.stdout.printf("%s: not tried\n", command)
			continue
		}
		a.stdout.printf("trying %s\n", command)
		outcomes, err := check.Run(ctx, owner.Dir, []string{command}, logs, "", timeout)
		if err != nil {
			return nil, err
		}
		t := tried{command: command}
		for _, o := range outcomes {
			if !o.Passed() {
				t.status, t.failure = status(o), failure(o)
			}
		}
		results = append(results, t)
		if t.failure == "" {
			a.stdout.printf("%s: passes\n", command)
		} else {
			a.stdout.printf("%s: fails: %s\n", command, t.failure)
			if i == 0 && needsFirst != nil && slices.ContainsFunc(commands[1:], needsFirst) {
				a.stdout.printf("Since the install failed, the checks that need it are not tried, and are commented out: with the node_modules there is, they could pass here and fail in every fresh checkout.\n")
			}
		}
	}
	return results, nil
}

// status is how a check that failed has ended.
func status(o check.Outcome) string {
	switch {
	case o.TimedOut:
		return "timed out"
	case o.ExitCode < 0:
		return "killed by a signal"
	}
	return fmt.Sprintf("exit status %d", o.ExitCode)
}

// failure is why a check has failed, on one line.
func failure(o check.Outcome) string {
	why := status(o)
	if last := lastLine(o.OutputPath); last != "" {
		why += ": " + last
	}
	return clip(why, maxReason)
}

// lastLine is the last line of a file that has something to show.
func lastLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(0, info.Size()-maxLastLine)
	text, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.ToValidUTF8(string(text), ""), "\n")
	for _, line := range slices.Backward(lines) {
		if line = plainLine(line); line != "" {
			return line
		}
	}
	return ""
}

// tellChanges says what the checks have changed in the working tree.
func (a *app) tellChanges(ctx context.Context, owner gitx.Owner, before string) error {
	after, err := owner.Status(ctx)
	if err != nil || after == before {
		return err
	}
	a.stdout.printf("The checks have changed the working tree. `git status --porcelain` differs in:\n")
	was, is := strings.Split(before, "\n"), strings.Split(after, "\n")
	for _, line := range is {
		if line != "" && !slices.Contains(was, line) {
			a.stdout.printf("    %s\n", line)
		}
	}
	for _, line := range was {
		if line != "" && !slices.Contains(is, line) {
			a.stdout.printf("    no longer: %s\n", line)
		}
	}
	return nil
}

// The first line of the file, which says where it counts.
const (
	repoHeader  = "# For the factory. It counts once it is on the base branch at origin.\n"
	localHeader = "# For the factory: your own config for this repo, which it reads instead of the repo's .factory.yml.\n"
)

// starter is the text of the file, after its header. The checks that fail are
// comments, with how they ended and nothing of what they printed.
func starter(cfg config.Config, results []tried, header string) (string, error) {
	var b bytes.Buffer
	var checks bytes.Buffer
	passed, failed, untried := 0, 0, 0
	for _, t := range results {
		if t.untried {
			untried++
		}
		if t.failure != "" {
			failed++
			fmt.Fprintf(&checks, "  # - %s  # %s\n", t.command, t.status)
			continue
		}
		value, err := yaml.Marshal(t.command)
		if err != nil {
			return "", err
		}
		passed++
		fmt.Fprintf(&checks, "  - %s", value)
	}

	base, err := yaml.Marshal(cfg.Base)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "%slanguage: %s\nbase: %s", header, cfg.Language, base)
	b.WriteString("# These must pass before anyone sees a job. Each runs in a fresh checkout.\n")
	if failed > untried {
		b.WriteString("# Those that are commented out failed when `factory init` tried them.\n")
	}
	if untried > 0 {
		b.WriteString("# Those not tried need the install, which failed.\n")
	}
	if passed == 0 {
		b.WriteString("# There must be at least one.\nchecks: []\n")
	} else {
		b.WriteString("checks:\n")
	}
	b.Write(checks.Bytes())
	reviewers, err := inline(cfg.Reviewers)
	if err != nil {
		return "", err
	}
	protected, err := inline(cfg.Protected)
	if err != nil {
		return "", err
	}
	l := cfg.Limits
	// 45m0s is 45m.
	timeout := strings.TrimSuffix(l.StepTimeout.String(), "m0s")
	if timeout != l.StepTimeout.String() {
		timeout += "m"
	}
	fmt.Fprintf(&b, "reviewers: %s\nmodels: %s\nlimits: { rounds: %d, step-timeout: %s, step-tokens: %d, step-turns: %d, job-tokens: %d }\nprotected: %s\n",
		reviewers, modelsBlock(cfg.Models.Builder, cfg.Models.Reviewer), l.Rounds, timeout, l.StepTokens, l.StepTurns, l.JobTokens, protected)
	return b.String(), nil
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

// writeNew writes a file that must not be there, nor a link instead of it.
func writeNew(path, text string, mode fs.FileMode) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if errors.Is(err, fs.ErrExist) {
		return alreadyThere(path)
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}
