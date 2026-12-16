package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// defaultModel is the model of every agent role that the starter config names,
// unless init is given another. It is the shell's own model, which is the one
// the gateway is known to serve.
const defaultModel = "premium-shell"

// gateAttempts is how many times the gate finder is asked: once more if its
// reply could not be read.
const gateAttempts = 2

// init writes a .factory.yml with the gates that a model proposes from
// reading the repo, or with --local the owner's own config for the repo. It
// runs none of them, only writes that file, and commits nothing.
func (a *app) init(ctx context.Context, _ []string) error {
	if err := checkKey(); err != nil {
		return err
	}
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
	defaults, err := initDefaults(a.profile)
	if err != nil {
		return err
	}
	runner, err := newRunner(defaults.Gateway)
	if err != nil {
		return err
	}
	model := cmp.Or(a.model, defaultModel)
	a.stdout.printf("%s reads the repo to propose its gates\n", model)
	p, unread, stale, err := proposeGates(ctx, runner, owner, model, defaults.Limits)
	if err != nil {
		return err
	}
	if stale != nil {
		a.stderr.printf("warning: %s. Delete it by hand: it may hold files of your repo that the model read.\n", oneLine(stale.Error()))
	}
	if p.Base != "" {
		known, err := owner.IsRemoteBranch(ctx, p.Base)
		if err != nil {
			return err
		}
		if known {
			base = p.Base
		} else {
			a.stdout.printf("The model proposed the base %q, which is not used: origin has no branch of that name, as far as this repo knows.\n", p.Base)
		}
	}
	text, err := starter(p, base, model, a.profile, header)
	if err != nil {
		return err
	}
	if len(p.Gates) > 0 {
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
	empty := fmt.Sprintf("The list in %s is empty, and `factory run` would refuse it: add at least one", path)
	switch {
	case unread != nil:
		return fmt.Errorf("the model's reply could not be read: %w. No gates were found. %s", unread, empty)
	case len(p.Gates) == 0:
		return fmt.Errorf("no gates were found. %s", empty)
	}
	a.stdout.printf("The gates are a model's proposal, and were not run: try each one before you rely on it.\n")
	return nil
}

// initDefaults is the config that init's file has but for its gates. The
// gateway of the profile is resolved as the config resolves it; with no
// profile, the config has no gateway key.
func initDefaults(profile string) (config.Config, error) {
	text := "gates: [x]\nmodels: { manager: m, worker: m }\n"
	if profile == "" {
		return config.Parse([]byte(text))
	}
	// init has no gateway.base to set, so it says what applies to it.
	if p, ok := gateway.ProfileByName(profile); ok && p.Base == "" && os.Getenv(config.GatewayURLVariable) == "" {
		return config.Config{}, fmt.Errorf("--profile %s needs the gateway's URL: set %s", profile, config.GatewayURLVariable)
	}
	cfg, err := config.Parse([]byte(text + "gateway: { profile: " + yamlScalar(profile) + " }\n"))
	if err != nil {
		return config.Config{}, fmt.Errorf("--profile %s: %w", profile, err)
	}
	return cfg, nil
}

// proposeGates runs the gate finder, which reads the repo and runs nothing,
// and asks once more if its reply could not be read. unread is why the last
// reply could not be. The gate finder reads the files committed at HEAD, in a
// copy of them: not the owner's working tree, its .git or files that are not
// committed. The copy is removed after. If that fails and nothing else did,
// stale says which folder is left: the proposal is still good.
func proposeGates(ctx context.Context, runner *runtime.Runner, owner gitx.Owner, model string, limits config.Limits) (p proposal, unread, stale, err error) {
	tmp, err := os.MkdirTemp("", "factory-init-")
	if err != nil {
		return proposal{}, nil, nil, err
	}
	defer func() {
		rmErr := gitx.RemoveTree(tmp)
		switch {
		case rmErr == nil:
		case err != nil:
			err = errors.Join(err, rmErr)
		default:
			stale = fmt.Errorf("%s could not be removed: %w", tmp, rmErr)
		}
	}()
	dir, err := owner.Snapshot(ctx, filepath.Join(tmp, "repo"))
	if err != nil {
		return proposal{}, nil, nil, err
	}
	logs := filepath.Join(tmp, "logs")
	if err := os.Mkdir(logs, 0o700); err != nil {
		return proposal{}, nil, nil, err
	}
	parseError := ""
	for i := range gateAttempts {
		res, err := runner.Run(ctx, runtime.Request{
			Agent:          runtime.GateFinder,
			Model:          model,
			Dir:            dir,
			Prompt:         prompt.Gates(parseError),
			ReadOnly:       true,
			MaxTurns:       limits.StepTurns,
			Timeout:        limits.StepTimeout,
			TranscriptPath: filepath.Join(logs, fmt.Sprintf("gates-%d.jsonl", i+1)),
		})
		if ctx.Err() != nil {
			return proposal{}, nil, nil, ctx.Err()
		}
		if err != nil {
			return proposal{}, nil, nil, stepError(err, "init")
		}
		if p, unread = parseProposal(res.Final); unread == nil {
			return p, nil, nil, nil
		}
		parseError = unread.Error()
	}
	return proposal{}, unread, nil, nil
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
