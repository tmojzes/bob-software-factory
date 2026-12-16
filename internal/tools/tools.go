// Package tools is the tool set an agent step runs, and the rules that keep
// it inside the step's directory and away from protected files.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/proc"
)

const (
	// maxOutput is the most of a command's output the model sees. A step's
	// context is worth more than a runaway command's first megabytes.
	maxOutput = 64 * 1024
	// truncatedMarker is the line that says output was cut. It is on a line of
	// its own so that it cannot be taken for part of the output.
	truncatedMarker = "[output truncated: showing the first 64 KiB]"
	// defaultBashTimeout is bash's wall clock when the call names none.
	defaultBashTimeout = 2 * time.Minute
	// maxBashTimeout is the most a bash call may ask for.
	maxBashTimeout = 5 * time.Minute
)

// Def is a tool as the model sees it: the name, description and the JSON
// schema of the arguments of an OpenAI function.
type Def struct {
	Name        string
	Description string
	Schema      string
}

// Set is the tools of one step. Paths given to them are relative to dir, and
// none may leave it, by a link either. Only bash is not held to that.
type Set struct {
	dir      string
	readOnly bool
	// protected are the patterns the factory protects, and allowed the ones
	// the approved spec names. A write to a protected path is refused unless
	// an allowed pattern matches it too.
	protected, allowed []string
	// notes appends one note to the agent's memory. Without it there is no
	// notes tool.
	notes func(string) error
	// pidFile records the bash tool's process group while it runs, for
	// proc.KillStale. Empty keeps none.
	pidFile string
}

// NewSet returns the tools for a step in dir. readOnly leaves only the tools
// that read: read_file, glob, grep and notes.
func NewSet(dir string, readOnly bool, protected, allowed []string, notes func(string) error) *Set {
	return &Set{dir: dir, readOnly: readOnly, protected: protected, allowed: allowed, notes: notes}
}

// WithPIDFile makes the bash tool record its process group in path while it
// runs, so that a later run can end what a killed factory left behind.
func (s *Set) WithPIDFile(path string) *Set {
	s.pidFile = path
	return s
}

var (
	readFileDef = Def{
		Name:        "read_file",
		Description: "Read a text file from the working directory.",
		Schema:      `{"type":"object","properties":{"path":{"type":"string","description":"Path of the file, relative to the working directory."}},"required":["path"]}`,
	}
	writeFileDef = Def{
		Name:        "write_file",
		Description: "Write a file in the working directory, creating its directory and replacing the file if it exists.",
		Schema:      `{"type":"object","properties":{"path":{"type":"string","description":"Path of the file, relative to the working directory."},"content":{"type":"string","description":"The complete new contents of the file."}},"required":["path","content"]}`,
	}
	editFileDef = Def{
		Name:        "edit_file",
		Description: "Replace one exact occurrence of old text in a file with new text. It fails if the old text is absent or appears more than once.",
		Schema:      `{"type":"object","properties":{"path":{"type":"string","description":"Path of the file, relative to the working directory."},"old":{"type":"string","description":"The exact text to replace."},"new":{"type":"string","description":"The replacement text."}},"required":["path","old","new"]}`,
	}
	globDef = Def{
		Name:        "glob",
		Description: "List the files whose path matches a glob pattern, relative to the working directory.",
		Schema:      `{"type":"object","properties":{"pattern":{"type":"string","description":"A glob such as *.go or **/testdata/*.json."}},"required":["pattern"]}`,
	}
	grepDef = Def{
		Name:        "grep",
		Description: "Search files for a regular expression and list the matching lines as path:line: text.",
		Schema:      `{"type":"object","properties":{"pattern":{"type":"string","description":"A Go regular expression."},"path":{"type":"string","description":"A file or directory relative to the working directory. Empty searches the whole working directory."}},"required":["pattern"]}`,
	}
	bashDef = Def{
		Name:        "bash",
		Description: "Run a shell command with bash in the working directory and return its output. It cannot use the API key.",
		Schema:      `{"type":"object","properties":{"command":{"type":"string","description":"The command to run with bash -c."},"timeout_seconds":{"type":"integer","description":"Wall clock in seconds, at most 300. Defaults to 120."}},"required":["command"]}`,
	}
	notesDef = Def{
		Name:        "notes",
		Description: "Append a note to your memory for later steps.",
		Schema:      `{"type":"object","properties":{"note":{"type":"string","description":"The note to remember."}},"required":["note"]}`,
	}
)

// Defs returns the tools of the set, as the model sees them.
func (s *Set) Defs() []Def {
	defs := []Def{readFileDef}
	if !s.readOnly {
		defs = append(defs, writeFileDef, editFileDef)
	}
	defs = append(defs, globDef, grepDef)
	if !s.readOnly {
		defs = append(defs, bashDef)
	}
	if s.notes != nil {
		defs = append(defs, notesDef)
	}
	return defs
}

// Execute runs one tool call. A refusal or any other failure the model can
// act on is a result starting "ERROR:"; only a failure of the harness itself
// is an error.
func (s *Set) Execute(ctx context.Context, name, argsJSON string) (string, error) {
	switch name {
	case "read_file":
		return s.readFile(argsJSON)
	case "write_file":
		if s.readOnly {
			return notAvailable(name), nil
		}
		return s.writeFile(argsJSON)
	case "edit_file":
		if s.readOnly {
			return notAvailable(name), nil
		}
		return s.editFile(argsJSON)
	case "glob":
		return s.glob(argsJSON)
	case "grep":
		return s.grep(argsJSON)
	case "bash":
		if s.readOnly {
			return notAvailable(name), nil
		}
		return s.bash(ctx, argsJSON)
	case "notes":
		if s.notes == nil {
			return toolError("notes: not available in this step"), nil
		}
		return s.note(argsJSON)
	default:
		return toolError("unknown tool %q", name), nil
	}
}

// toolError is a failure the model sees.
func toolError(format string, args ...any) string {
	return "ERROR: " + fmt.Sprintf(format, args...)
}

// notAvailable is the refusal of a tool a read-only step does not have.
func notAvailable(name string) string {
	return toolError("%s is not available in a read-only step", name)
}

// resolve returns the cleaned path relative to the set's dir. An absolute
// path, or one that leaves dir, is refused. A link on the way is not looked at
// here: the file tools open the path through a root, which refuses one that
// leads outside dir.
func (s *Set) resolve(p string) (rel string, err error) {
	if p == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is absolute; paths are relative to the working directory", p)
	}
	clean := filepath.Clean(filepath.FromSlash(p))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q leaves the working directory", p)
	}
	return clean, nil
}

// withRoot calls fn with the step's directory as a root, which no path and no
// link inside it leads out of.
func (s *Set) withRoot(fn func(root *os.Root) error) error {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	return errors.Join(fn(root), root.Close())
}

// escapes is what os says of a path, or a link on it, that leads out of a root.
const escapes = "path escapes from parent"

// fail is the result of a tool whose file call failed on path p.
func fail(tool, p string, err error) string {
	if strings.Contains(err.Error(), escapes) {
		return toolError("%s: %s leads outside the repository", tool, filepath.ToSlash(p))
	}
	return toolError("%s: %v", tool, err)
}

// refusesWrite reports whether rel is protected and no allowed pattern names
// it.
func (s *Set) refusesWrite(rel string) bool {
	return config.Matches(s.protected, rel) && !config.Matches(s.allowed, rel)
}

func (s *Set) readFile(argsJSON string) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("read_file: invalid arguments: %v", err), nil
	}
	rel, err := s.resolve(args.Path)
	if err != nil {
		return toolError("read_file: %v", err), nil
	}
	var b []byte
	if err := s.withRoot(func(root *os.Root) (err error) {
		b, err = root.ReadFile(rel)
		return err
	}); err != nil {
		return fail("read_file", args.Path, err), nil
	}
	// A lockfile or generated file can be larger than the whole step's
	// context, so a read is capped like a command's output.
	return capOutput(string(b)), nil
}

func (s *Set) writeFile(argsJSON string) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("write_file: invalid arguments: %v", err), nil
	}
	clean, err := s.resolve(args.Path)
	if err != nil {
		return toolError("write_file: %v", err), nil
	}
	rel := filepath.ToSlash(clean)
	if s.refusesWrite(rel) {
		return toolError("write_file: %s is protected; the approved spec must name it", rel), nil
	}
	if err := s.withRoot(func(root *os.Root) error {
		if err := root.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
			return err
		}
		return root.WriteFile(clean, []byte(args.Content), 0o644)
	}); err != nil {
		return fail("write_file", args.Path, err), nil
	}
	return fmt.Sprintf("wrote %s (%d bytes)", rel, len(args.Content)), nil
}

func (s *Set) editFile(argsJSON string) (string, error) {
	var args struct {
		Path string `json:"path"`
		Old  string `json:"old"`
		New  string `json:"new"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("edit_file: invalid arguments: %v", err), nil
	}
	if args.Old == "" {
		return toolError("edit_file: old is required and must not be empty"), nil
	}
	clean, err := s.resolve(args.Path)
	if err != nil {
		return toolError("edit_file: %v", err), nil
	}
	rel := filepath.ToSlash(clean)
	if s.refusesWrite(rel) {
		return toolError("edit_file: %s is protected; the approved spec must name it", rel), nil
	}
	var refusal string
	if err := s.withRoot(func(root *os.Root) error {
		b, err := root.ReadFile(clean)
		if err != nil {
			return err
		}
		content := string(b)
		switch n := strings.Count(content, args.Old); {
		case n == 0:
			refusal = toolError("edit_file: %s does not contain the old text", rel)
			return nil
		case n > 1:
			refusal = toolError("edit_file: the old text appears %d times in %s; make it unique", n, rel)
			return nil
		}
		info, err := root.Stat(clean)
		if err != nil {
			return err
		}
		updated := strings.Replace(content, args.Old, args.New, 1)
		return root.WriteFile(clean, []byte(updated), info.Mode().Perm())
	}); err != nil {
		return fail("edit_file", args.Path, err), nil
	}
	if refusal != "" {
		return refusal, nil
	}
	return fmt.Sprintf("edited %s", rel), nil
}

func (s *Set) glob(argsJSON string) (string, error) {
	var args struct {
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("glob: invalid arguments: %v", err), nil
	}
	if _, err := s.resolve(args.Pattern); err != nil {
		return toolError("glob: %v", err), nil
	}
	pattern := filepath.ToSlash(filepath.Clean(filepath.FromSlash(args.Pattern)))
	var rels []string
	err := s.withRoot(func(root *os.Root) error {
		if !strings.Contains(pattern, "**") {
			var err error
			rels, err = fs.Glob(root.FS(), pattern)
			return err
		}
		// fs.Glob reads ** as *, so it never sees a deep file. Walk the
		// step's directory instead, and match each path with ** as any depth.
		// The walk does not follow a link, and the root refuses one that
		// leads outside.
		return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if rel == "." {
					return walkErr
				}
				return nil
			}
			if rel == "." {
				return nil
			}
			ok, err := matchAnyDepth(pattern, rel)
			if ok {
				rels = append(rels, rel)
			}
			return err
		})
	})
	if err != nil {
		return toolError("glob: %v", err), nil
	}
	slices.Sort(rels)
	return strings.Join(rels, "\n"), nil
}

// matchAnyDepth reports whether rel matches pattern, where a whole pattern
// segment of ** matches any number of path segments, including none. Every
// other segment is a path.Match glob.
func matchAnyDepth(pattern, rel string) (bool, error) {
	pat, name := strings.Split(pattern, "/"), strings.Split(rel, "/")
	type state struct{ i, j int }
	seen := map[state]bool{}
	memo := map[state]bool{}
	var match func(i, j int) (bool, error)
	match = func(i, j int) (bool, error) {
		st := state{i, j}
		if seen[st] {
			return memo[st], nil
		}
		seen[st] = true
		var ok bool
		var err error
		defer func() { memo[st] = ok }()
		if i == len(pat) {
			ok = j == len(name)
			return ok, nil
		}
		if pat[i] == "**" {
			for k := j; k <= len(name); k++ {
				if ok, err = match(i+1, k); err != nil || ok {
					return ok, err
				}
			}
			return false, nil
		}
		if j == len(name) {
			return false, nil
		}
		if ok, err = path.Match(pat[i], name[j]); err != nil || !ok {
			return false, err
		}
		ok, err = match(i+1, j+1)
		return ok, err
	}
	return match(0, 0)
}

func (s *Set) grep(argsJSON string) (string, error) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("grep: invalid arguments: %v", err), nil
	}
	if args.Pattern == "" {
		return toolError("grep: pattern is required"), nil
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return toolError("grep: %v", err), nil
	}
	if args.Path == "" {
		args.Path = "."
	}
	start, err := s.resolve(args.Path)
	if err != nil {
		return toolError("grep: %v", err), nil
	}
	var out strings.Builder
	// The walk does not follow a link, and a file that is one is read through
	// the root, which refuses one that leads outside.
	err = s.withRoot(func(root *os.Root) error {
		return fs.WalkDir(root.FS(), filepath.ToSlash(start), func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if rel == filepath.ToSlash(start) {
					return walkErr
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			b, err := root.ReadFile(rel)
			if err != nil {
				return nil
			}
			for i, line := range strings.Split(string(b), "\n") {
				if re.MatchString(line) {
					fmt.Fprintf(&out, "%s:%d:%s\n", rel, i+1, line)
					// A search of a large tree can find more than the step's
					// context holds; stop at the same cap as a command's output.
					if out.Len() > maxOutput {
						return fs.SkipAll
					}
				}
			}
			return nil
		})
	})
	if err != nil {
		return fail("grep", args.Path, err), nil
	}
	return capOutput(out.String()), nil
}

func (s *Set) bash(ctx context.Context, argsJSON string) (string, error) {
	var args struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("bash: invalid arguments: %v", err), nil
	}
	if strings.TrimSpace(args.Command) == "" {
		return toolError("bash: command is required"), nil
	}
	timeout := bashTimeout(args.TimeoutSeconds)
	// proc.Run strips BOB_API_KEY and the session marker from the inherited
	// environment, so the key cannot reach the command.
	res, runErr := proc.Run(ctx, proc.Cmd{
		Dir:     s.dir,
		Args:    []string{"bash", "-c", args.Command},
		Timeout: timeout,
		PIDFile: s.pidFile,
	})
	output := combineOutput(res.Stdout, res.Stderr)
	if runErr != nil {
		// A cancelled step is the harness's, not the model's.
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(runErr, proc.ErrTimeout) {
			return capOutput(toolError("bash: timed out after %s\n%s", timeout, output)), nil
		}
		return capOutput(toolError("bash: %v\n%s", runErr, output)), nil
	}
	if res.ExitCode != 0 {
		output = fmt.Sprintf("exit status %d\n%s", res.ExitCode, output)
	}
	return capOutput(output), nil
}

// bashTimeout is bash's wall clock for a call that asked for seconds. A call
// that names none gets the default, and none may exceed maxBashTimeout.
func bashTimeout(seconds int) time.Duration {
	switch {
	case seconds <= 0:
		return defaultBashTimeout
	case seconds >= int(maxBashTimeout/time.Second):
		return maxBashTimeout
	default:
		return time.Duration(seconds) * time.Second
	}
}

// combineOutput puts standard output and standard error together, one after
// the other, without running them into one line.
func combineOutput(stdout, stderr string) string {
	if stderr == "" {
		return stdout
	}
	if stdout != "" && !strings.HasSuffix(stdout, "\n") {
		stdout += "\n"
	}
	return stdout + stderr
}

// capOutput cuts s to maxOutput bytes, on a rune boundary, and says so on a
// line of its own.
func capOutput(s string) string {
	if len(s) <= maxOutput {
		return s
	}
	cut := maxOutput
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	out := s[:cut]
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + truncatedMarker
}

func (s *Set) note(argsJSON string) (string, error) {
	var args struct {
		Note string `json:"note"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return toolError("notes: invalid arguments: %v", err), nil
	}
	if strings.TrimSpace(args.Note) == "" {
		return toolError("notes: note is required"), nil
	}
	if err := s.notes(args.Note); err != nil {
		// Writing the agent's memory is the harness's business; the model
		// cannot act on a failure to do it.
		return "", fmt.Errorf("notes: %w", err)
	}
	return "noted", nil
}
