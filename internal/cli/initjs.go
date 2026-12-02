package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

// detectLanguage is the language of the repo at dir, if only one can be.
func detectLanguage(dir string) (string, error) {
	goMod, js := present(filepath.Join(dir, "go.mod")), present(filepath.Join(dir, "package.json"))
	switch {
	case goMod && !js:
		return config.Go, nil
	case js && !goMod:
		return config.JavaScript, nil
	case goMod:
		return "", errors.New("the repo has a go.mod and a package.json: name its language with --language go or --language javascript")
	}
	return "", errors.New("the repo has neither a go.mod nor a package.json at the top: name its language with --language go or --language javascript")
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// packageJSON is what init reads of a package.json.
type packageJSON struct {
	Dependencies    map[string]json.RawMessage `json:"dependencies"`
	DevDependencies map[string]json.RawMessage `json:"devDependencies"`
	PackageManager  string                     `json:"packageManager"`
	Jest            json.RawMessage            `json:"jest"`
	Mocha           json.RawMessage            `json:"mocha"`
	ESLintConfig    json.RawMessage            `json:"eslintConfig"`
}

func (p packageJSON) uses(name string) bool {
	_, dep := p.Dependencies[name]
	_, dev := p.DevDependencies[name]
	return dep || dev
}

// lockfiles are the ones init knows, in the order it prefers them.
var lockfiles = []string{"pnpm-lock.yaml", "yarn.lock", "package-lock.json"}

// suggestJavaScript returns the checks to try in a JavaScript repo, and what
// the owner should know about them. No check runs a script of package.json,
// which a job may change; tools run through npx --no-install, which fails
// rather than fetch one that is not installed.
func suggestJavaScript(dir string) (commands, notes []string, err error) {
	path := filepath.Join(dir, "package.json")
	data, there, err := config.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if !there {
		return nil, nil, fmt.Errorf("%s is missing: a JavaScript repo needs one at the top", path)
	}
	var pkg packageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}

	var found []string
	for _, name := range lockfiles {
		if present(filepath.Join(dir, name)) {
			found = append(found, name)
		}
	}
	install := "npm install"
	if len(found) == 0 {
		notes = append(notes, "There is no lockfile: commit one, so that the checks install the versions you have tested.")
	} else {
		if len(found) > 1 {
			notes = append(notes, fmt.Sprintf("There are several lockfiles (%s): the checks install with %s.", strings.Join(found, ", "), found[0]))
		}
		switch found[0] {
		case "pnpm-lock.yaml":
			install = "pnpm install --frozen-lockfile"
		case "yarn.lock":
			install = "yarn install --frozen-lockfile"
			if present(filepath.Join(dir, ".yarnrc.yml")) || modernYarn(pkg.PackageManager) {
				install = "yarn install --immutable"
			}
		default:
			install = "npm ci"
		}
	}
	commands = append(commands, install)

	switch {
	case pkg.uses("vitest"):
		commands = append(commands, "npx --no-install vitest run")
	case pkg.uses("jest"):
		commands = append(commands, "npx --no-install jest --ci")
	case pkg.uses("mocha"):
		commands = append(commands, "npx --no-install mocha")
	default:
		commands = append(commands, "node --test")
	}
	if pkg.uses("eslint") {
		commands = append(commands, "npx --no-install eslint .")
	}

	for _, inside := range []struct {
		key  string
		raw  json.RawMessage
		file string
	}{{"jest", pkg.Jest, "jest.config.js"}, {"mocha", pkg.Mocha, ".mocharc.json"}, {"eslintConfig", pkg.ESLintConfig, "eslint.config.js"}} {
		if len(inside.raw) > 0 {
			notes = append(notes, fmt.Sprintf("package.json configures %s, and a job may change package.json: move that to %s, which is protected.", inside.key, inside.file))
		}
	}
	return commands, notes, nil
}

// modernYarn tells whether a packageManager field names Yarn 2 or later.
func modernYarn(packageManager string) bool {
	version, ok := strings.CutPrefix(packageManager, "yarn@")
	if !ok {
		return false
	}
	major, err := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	return err == nil && major >= 2
}

// checkLanguage refuses a --language that is not one the factory knows.
func checkLanguage(language string) error {
	if language == "" || config.Known(language) {
		return nil
	}
	return usageError(fmt.Sprintf("--language %q is not one the factory knows: use go or javascript", language))
}
