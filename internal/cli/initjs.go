package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

// The languages init picks suggestions for. The config does not name one.
const (
	languageGo = "go"
	languageJS = "javascript"
)

// detectLanguage is the language of the repo at dir, if only one can be.
func detectLanguage(dir string) (string, error) {
	goMod, js := present(filepath.Join(dir, "go.mod")), present(filepath.Join(dir, "package.json"))
	switch {
	case goMod && !js:
		return languageGo, nil
	case js && !goMod:
		return languageJS, nil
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
	dependencies, devDependencies, scripts map[string]json.RawMessage
	packageManager                         string
	// fields are all of them, by their exact names.
	fields map[string]json.RawMessage
}

// readPackageJSON decodes a package.json as Node does: with exact names, and
// without a byte order mark. A field of another type is ignored, and said so.
func readPackageJSON(path string, data []byte) (pkg packageJSON, notes []string, err error) {
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	if err := json.Unmarshal(data, &pkg.fields); err != nil || pkg.fields == nil {
		if json.Valid(data) {
			err = errors.New("it is not a JSON object")
		}
		return packageJSON{}, nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, into := range map[string]any{"dependencies": &pkg.dependencies, "devDependencies": &pkg.devDependencies, "scripts": &pkg.scripts, "packageManager": &pkg.packageManager} {
		if raw, ok := pkg.fields[name]; ok && json.Unmarshal(raw, into) != nil {
			notes = append(notes, fmt.Sprintf("In package.json, %s is not of the type that init expects, so it is ignored.", name))
		}
	}
	slices.Sort(notes)
	return pkg, notes, nil
}

func (p packageJSON) uses(name string) bool {
	_, dep := p.dependencies[name]
	_, dev := p.devDependencies[name]
	return dep || dev
}

// testScript is the script of package.json that runs the tests.
func (p packageJSON) testScript() string {
	var script string
	_ = json.Unmarshal(p.scripts["test"], &script)
	return strings.TrimSpace(script)
}

// lockfiles are the ones init knows, in the order it prefers them.
var lockfiles = []string{"pnpm-lock.yaml", "yarn.lock", "package-lock.json", "npm-shrinkwrap.json"}

const (
	// nodeTest is the test runner of Node, for a repo without another.
	nodeTest = "node --test"
	// installedBin is where the install puts the tools of the dependencies.
	installedBin = "./node_modules/.bin/"
	// vmModules is the flag of node without which jest cannot run ES modules.
	vmModules = "--experimental-vm-modules"
	// nodeOptions is how a check sets that flag.
	nodeOptions = "NODE_OPTIONS=" + vmModules + " "
)

// needsInstall tells whether a suggested JavaScript check needs the install.
func needsInstall(command string) bool {
	command = strings.TrimPrefix(command, nodeOptions)
	return strings.HasPrefix(command, installedBin) || command == nodeTest
}

// suggestJavaScript returns the checks to try in a JavaScript repo, and what
// the owner should know about them. The install comes first, then the linter,
// then the tests, so that code the tests run cannot change the linter's
// config first. No check runs a script of package.json, nor a lifecycle
// script of a dependency, which a job may change. Tools run from
// node_modules/.bin, so a missing one fails; npx is not used, since it runs
// a bin of the repo's own package.json of that name, with its scripts.
func suggestJavaScript(dir string) (commands, notes []string, err error) {
	path := filepath.Join(dir, "package.json")
	data, there, err := config.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if !there {
		return nil, nil, fmt.Errorf("%s is missing: a JavaScript repo needs one at the top", path)
	}
	pkg, notes, err := readPackageJSON(path, data)
	if err != nil {
		return nil, nil, err
	}

	var found []string
	for _, name := range lockfiles {
		if present(filepath.Join(dir, name)) {
			found = append(found, name)
		}
	}
	install, rebuild := "npm install --ignore-scripts", "npm rebuild <package>"
	if len(found) == 0 {
		notes = append(notes, "There is no lockfile: commit one, so that the checks install the versions you have tested.")
	} else {
		if len(found) > 1 {
			notes = append(notes, fmt.Sprintf("There are several lockfiles (%s): the checks install with %s.", strings.Join(found, ", "), found[0]))
		}
		switch found[0] {
		case "pnpm-lock.yaml":
			install, rebuild = "pnpm install --frozen-lockfile --ignore-scripts", "pnpm rebuild <package>"
		case "yarn.lock":
			install = "yarn install --frozen-lockfile --ignore-scripts"
			modern, err := modernYarn(dir, pkg.packageManager)
			if err != nil {
				return nil, nil, err
			}
			if modern {
				install, rebuild = "yarn install --immutable --mode=skip-build", "yarn rebuild <package>"
				// Yarn 2 has no --mode, which Yarn 3 added.
				if major, ok := yarnMajor(pkg.packageManager); ok && major == 2 {
					install = "yarn install --immutable --skip-builds"
				}
				notes = append(notes, "Yarn 2 and later still run code to fetch some dependencies, such as exec: and git dependencies: the reviewers must catch such a change.")
				pnp, err := plugNPlay(dir)
				if err != nil {
					return nil, nil, err
				}
				if pnp {
					notes = append(notes, "Yarn may use Plug'n'Play here, which makes no node_modules: the checks need nodeLinker: node-modules in .yarnrc.yml.")
				}
			}
		default:
			install = "npm ci --ignore-scripts"
		}
	}
	commands = append(commands, install)
	notes = append(notes, "The install runs no lifecycle scripts, of package.json or of the dependencies, since a job may change them. "+
		"A dependency that needs its build scripts needs a check that you add after the install: for example "+rebuild+", which runs only that package's scripts.")

	if pkg.uses("eslint") {
		commands = append(commands, installedBin+"eslint .")
	}
	switch {
	case pkg.uses("vitest"):
		commands = append(commands, installedBin+"vitest run --allowOnly=false")
	case pkg.uses("jest"):
		jest := installedBin + "jest --ci"
		// Jest runs tests that are ES modules only with this flag of node, which
		// the repo's own test script then sets.
		if strings.Contains(pkg.testScript(), vmModules) {
			jest = nodeOptions + jest
			notes = append(notes, "package.json's scripts.test runs node with "+vmModules+", so the jest check sets NODE_OPTIONS to it.")
		}
		commands = append(commands, jest)
	case pkg.uses("mocha"):
		commands = append(commands, installedBin+"mocha --forbid-only")
	default:
		commands = append(commands, nodeTest)
		// node --test passes if it finds no tests.
		if test := pkg.testScript(); test != "" && test != nodeTest {
			notes = append(notes, fmt.Sprintf("package.json has scripts.test: %s. init reads it and does not run it. "+
				"node --test passes if it finds no tests: add a check that runs that test runner directly, as "+installedBin+"<runner>.", clip(plainLine(test), maxReason)))
		}
	}

	for _, inside := range []struct{ key, file string }{{"jest", "jest.config.js"}, {"mocha", ".mocharc.json"}, {"eslintConfig", "eslint.config.js"}, {"eslintIgnore", ".eslintignore"}} {
		if _, ok := pkg.fields[inside.key]; ok {
			notes = append(notes, fmt.Sprintf("package.json configures %s, and a job may change package.json: move that to %s, which is protected.", inside.key, inside.file))
		}
	}
	return commands, notes, nil
}

// yarnMajor is the major version of Yarn that the packageManager field names.
func yarnMajor(packageManager string) (int, bool) {
	version, ok := strings.CutPrefix(packageManager, "yarn@")
	if !ok {
		return 0, false
	}
	major, err := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	return major, err == nil
}

// maxLockHeader is how much of yarn.lock is read for its header.
const maxLockHeader = 4 << 10

// modernYarn tells whether the repo uses Yarn 2 or later. The packageManager
// field decides, then the header of yarn.lock, then whether there is a
// .yarnrc.yml.
func modernYarn(dir, packageManager string) (bool, error) {
	if major, ok := yarnMajor(packageManager); ok {
		return major >= 2, nil
	}
	header, err := head(filepath.Join(dir, "yarn.lock"), maxLockHeader)
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(header) {
		switch strings.TrimSpace(line) {
		case "__metadata:":
			return true, nil
		case "# yarn lockfile v1":
			return false, nil
		}
	}
	return present(filepath.Join(dir, ".yarnrc.yml")), nil
}

// head is the start of a regular file, which may be large.
func head(path string, n int64) (string, error) {
	// Not blocked by a FIFO, which is no regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return string(data), nil
}

// plugNPlay tells whether Yarn 2 or later may install without node_modules,
// as it does unless .yarnrc.yml says otherwise.
func plugNPlay(dir string) (bool, error) {
	if present(filepath.Join(dir, ".pnp.cjs")) {
		return true, nil
	}
	path := filepath.Join(dir, ".yarnrc.yml")
	data, _, err := config.ReadFile(path)
	if err != nil {
		return false, err
	}
	var rc struct {
		NodeLinker string `yaml:"nodeLinker"`
	}
	if err := yaml.Unmarshal(data, &rc); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return rc.NodeLinker != "node-modules", nil
}

// checkLanguage refuses a --language that is not one the factory knows, if
// it was given.
func checkLanguage(language string, given bool) error {
	if !given || language == languageGo || language == languageJS {
		return nil
	}
	return usageError(fmt.Sprintf("--language %q is not one the factory knows: use go or javascript", language))
}
