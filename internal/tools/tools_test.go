package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tree makes a directory holding files and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// defNames are the names Defs gives, in order.
func defNames(defs []Def) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func hasDef(defs []Def, name string) bool {
	for _, d := range defs {
		if d.Name == name {
			return true
		}
	}
	return false
}

func TestDefs(t *testing.T) {
	s := NewSet(t.TempDir(), false, nil, nil, func(string) error { return nil })
	defs := s.Defs()
	want := []string{"read_file", "write_file", "edit_file", "glob", "grep", "bash", "notes"}
	if got := defNames(defs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Defs() names = %v, want %v", got, want)
	}
	for _, d := range defs {
		if d.Description == "" {
			t.Errorf("%s: empty description", d.Name)
		}
		var schema struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal([]byte(d.Schema), &schema); err != nil {
			t.Errorf("%s: schema is not JSON: %v", d.Name, err)
			continue
		}
		if schema.Type != "object" {
			t.Errorf("%s: schema type = %q, want object", d.Name, schema.Type)
		}
		if len(schema.Required) == 0 {
			t.Errorf("%s: schema names no required field", d.Name)
		}
		for _, r := range schema.Required {
			if _, ok := schema.Properties[r]; !ok {
				t.Errorf("%s: required %q is not a property", d.Name, r)
			}
		}
	}
}

// Without a notes callback the notes tool is not in the set.
func TestNoNotesTool(t *testing.T) {
	s := NewSet(t.TempDir(), false, nil, nil, nil)
	if hasDef(s.Defs(), "notes") {
		t.Error("Defs() has notes without a callback")
	}
	if got, err := s.Execute(context.Background(), "notes", `{"note":"x"}`); err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("Execute(notes) = %q, %v; want an ERROR result", got, err)
	}
}

func TestReadOnlySet(t *testing.T) {
	dir := tree(t, map[string]string{"README.md": "hello\n"})
	s := NewSet(dir, true, nil, nil, func(string) error { return nil })

	want := []string{"read_file", "glob", "grep", "notes"}
	if got := defNames(s.Defs()); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("read-only Defs() = %v, want %v", got, want)
	}
	for _, name := range []string{"write_file", "edit_file", "bash"} {
		if hasDef(s.Defs(), name) {
			t.Errorf("read-only Defs() has %s", name)
		}
	}

	args := map[string]string{
		"write_file": `{"path":"new.txt","content":"x"}`,
		"edit_file":  `{"path":"README.md","old":"hello","new":"bye"}`,
		"bash":       `{"command":"echo hi","timeout_seconds":10}`,
	}
	for name, arg := range args {
		got, err := s.Execute(context.Background(), name, arg)
		if err != nil {
			t.Errorf("%s: harness error %v; want a tool error", name, err)
		}
		if !strings.HasPrefix(got, "ERROR:") {
			t.Errorf("%s: result = %q; want an ERROR result", name, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Error("read-only write_file created a file")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || string(got) != "hello\n" {
		t.Errorf("read-only edit_file changed the file: %q, %v", got, err)
	}

	if got, err := s.Execute(context.Background(), "read_file", `{"path":"README.md"}`); err != nil || got != "hello\n" {
		t.Errorf("read_file = %q, %v", got, err)
	}
}

func TestProtectedPaths(t *testing.T) {
	dir := tree(t, map[string]string{
		".factory.yml":        "gates: [go]\n",
		".factory/state.json": "{}\n",
		"Taskfile.yml":        "version: 3\n",
	})
	protected := []string{".factory.yml", ".factory/", "**/eslint.config.*", "Taskfile.yml"}

	s := NewSet(dir, false, protected, nil, nil)
	refused := map[string]string{
		".factory.yml":         `{"path":".factory.yml","content":"x"}`,
		".factory/state.json":  `{"path":".factory/state.json","content":"x"}`,
		"eslint.config.js":     `{"path":"eslint.config.js","content":"x"}`,
		"src/eslint.config.ts": `{"path":"src/eslint.config.ts","content":"x"}`,
		"Taskfile.yml":         `{"path":"Taskfile.yml","content":"x"}`,
	}
	for path, arg := range refused {
		if got, err := s.Execute(context.Background(), "write_file", arg); err != nil || !strings.HasPrefix(got, "ERROR:") {
			t.Errorf("write_file(%s) = %q, %v; want an ERROR result", path, got, err)
		}
	}
	if got, err := s.Execute(context.Background(), "write_file", `{"path":"src/main.go","content":"package main\n"}`); err != nil || strings.HasPrefix(got, "ERROR:") {
		t.Fatalf("write_file(src/main.go) = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "src/main.go")); err != nil || string(got) != "package main\n" {
		t.Errorf("src/main.go = %q, %v", got, err)
	}

	// An edit of a protected file is refused as well.
	// The old text is in the file, so the protection is the only reason to
	// refuse.
	if got, err := s.Execute(context.Background(), "edit_file", `{"path":".factory.yml","old":"go","new":"javascript"}`); err != nil || !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "is protected") {
		t.Errorf("edit_file(.factory.yml) = %q, %v; want an ERROR result saying it is protected", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, ".factory.yml")); err != nil || string(got) != "gates: [go]\n" {
		t.Errorf(".factory.yml = %q, %v; want it unchanged", got, err)
	}

	// A spec that names the path makes it writable.
	allowed := NewSet(dir, false, protected, []string{"Taskfile.yml"}, nil)
	if got, err := allowed.Execute(context.Background(), "write_file", `{"path":"Taskfile.yml","content":"version: 3\n"}`); err != nil || strings.HasPrefix(got, "ERROR:") {
		t.Errorf("allowed write_file(Taskfile.yml) = %q, %v", got, err)
	}
	// The allowance is only for the named path.
	if got, err := allowed.Execute(context.Background(), "write_file", `{"path":".factory.yml","content":"x"}`); err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("allowed write_file(.factory.yml) = %q, %v; want an ERROR result", got, err)
	}
}

// A path that leaves the set's directory is refused, for every path tool.
func TestPathEscape(t *testing.T) {
	s := NewSet(tree(t, nil), false, nil, nil, nil)
	for _, tool := range []string{"read_file", "write_file", "edit_file"} {
		arg := `{"path":"../outside","content":"x","old":"a","new":"b"}`
		got, err := s.Execute(context.Background(), tool, arg)
		if err != nil || !strings.HasPrefix(got, "ERROR:") {
			t.Errorf("%s(../outside) = %q, %v; want an ERROR result", tool, got, err)
		}
	}
	if got, err := s.Execute(context.Background(), "read_file", `{"path":"/etc/passwd"}`); err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("read_file(/etc/passwd) = %q, %v; want an ERROR result", got, err)
	}
	if got, err := s.Execute(context.Background(), "glob", `{"pattern":"../*"}`); err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("glob(../*) = %q, %v; want an ERROR result", got, err)
	}
	if got, err := s.Execute(context.Background(), "grep", `{"pattern":"x","path":".."}`); err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("grep(path ..) = %q, %v; want an ERROR result", got, err)
	}
}

func TestBash(t *testing.T) {
	t.Setenv("BOB_API_KEY", "super-secret-key")
	dir := tree(t, nil)
	s := NewSet(dir, false, nil, nil, nil)

	got, err := s.Execute(context.Background(), "bash", `{"command":"pwd; printf 'key=%s\\n' \"${BOB_API_KEY-unset}\"","timeout_seconds":10}`)
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// bash may spell the directory logically or physically: on macOS the
	// temp dir sits behind the /var -> /private/var symlink, and pwd reports
	// whichever form it was given. Resolve what bash printed before asking
	// whether it is the same directory.
	lines := strings.Split(got, "\n")
	if len(lines) == 0 {
		t.Fatalf("bash output = %q", got)
	}
	gotDir, err := filepath.EvalSymlinks(lines[0])
	if err != nil || gotDir != wantDir {
		t.Errorf("bash pwd = %q, want %q", got, wantDir)
	}
	if strings.Contains(got, "super-secret-key") || !strings.Contains(got, "key=unset") {
		t.Errorf("bash environment = %q; the key must not reach it", got)
	}

	// A non-zero exit is a result, not a harness error.
	got, err = s.Execute(context.Background(), "bash", `{"command":"echo out; echo err >&2; exit 3","timeout_seconds":10}`)
	if err != nil {
		t.Fatalf("bash exit 3: %v", err)
	}
	for _, want := range []string{"exit status 3", "out", "err"} {
		if !strings.Contains(got, want) {
			t.Errorf("bash exit 3 output %q does not contain %q", got, want)
		}
	}

	// The timeout is enforced, and is a tool error.
	begin := time.Now()
	got, err = s.Execute(context.Background(), "bash", `{"command":"sleep 30","timeout_seconds":1}`)
	if err != nil {
		t.Fatalf("bash timeout: harness error %v; want a tool error", err)
	}
	if !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "timed out") {
		t.Errorf("bash timeout = %q; want an ERROR result saying timed out", got)
	}
	if elapsed := time.Since(begin); elapsed > 20*time.Second {
		t.Errorf("bash timeout took %v", elapsed)
	}

	// Output over 64 KiB is cut with a marker line.
	got, err = s.Execute(context.Background(), "bash", `{"command":"head -c 70000 /dev/zero | tr '\\0' 'a'","timeout_seconds":10}`)
	if err != nil {
		t.Fatalf("bash big output: %v", err)
	}
	if !strings.Contains(got, truncatedMarker) {
		t.Errorf("bash big output has no truncation marker")
	}
	if n := len(got); n > maxOutput+len(truncatedMarker)+1 {
		t.Errorf("bash big output is %d bytes, want at most %d plus the marker", n, maxOutput)
	}
	if strings.Count(got, "a") < maxOutput {
		t.Errorf("bash big output kept %d bytes, want %d", strings.Count(got, "a"), maxOutput)
	}
}

// A file or a search result larger than the cap is cut like a command's
// output, with the marker that says so: one lockfile must not blow the step's
// context.
func TestReadAndGrepAreCapped(t *testing.T) {
	big := strings.Repeat("x", maxOutput+1000)
	dir := tree(t, map[string]string{"big.txt": big})
	s := NewSet(dir, false, nil, nil, nil)

	got, err := s.Execute(context.Background(), "read_file", `{"path":"big.txt"}`)
	if err != nil {
		t.Fatalf("read_file big: %v", err)
	}
	if !strings.Contains(got, truncatedMarker) {
		t.Errorf("read_file big output has no truncation marker")
	}
	if n := len(got); n > maxOutput+len(truncatedMarker)+1 {
		t.Errorf("read_file big output is %d bytes, want at most %d plus the marker", n, maxOutput)
	}

	// A search with more matching lines than the cap is cut too.
	var matches strings.Builder
	for range 5000 {
		matches.WriteString("needle in a line\n")
	}
	dir = tree(t, map[string]string{"many.txt": matches.String()})
	s = NewSet(dir, false, nil, nil, nil)
	got, err = s.Execute(context.Background(), "grep", `{"pattern":"needle","path":"many.txt"}`)
	if err != nil {
		t.Fatalf("grep big: %v", err)
	}
	if !strings.Contains(got, truncatedMarker) {
		t.Errorf("grep big output has no truncation marker")
	}
	if n := len(got); n > maxOutput+len(truncatedMarker)+1 {
		t.Errorf("grep big output is %d bytes, want at most %d plus the marker", n, maxOutput)
	}
}

// The bash timeout comes from timeout_seconds and is capped at five minutes.
func TestBashTimeout(t *testing.T) {
	cases := []struct {
		seconds int
		want    time.Duration
	}{
		{0, defaultBashTimeout},
		{-1, defaultBashTimeout},
		{1, time.Second},
		{120, 2 * time.Minute},
		{5 * 60, maxBashTimeout},
		{10000, maxBashTimeout},
	}
	for _, tc := range cases {
		if got := bashTimeout(tc.seconds); got != tc.want {
			t.Errorf("bashTimeout(%d) = %v, want %v", tc.seconds, got, tc.want)
		}
	}
}

func TestEditTool(t *testing.T) {
	dir := tree(t, map[string]string{"main.go": "package main\n\nfunc main() {}\n"})
	s := NewSet(dir, false, nil, nil, nil)
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	got, err := s.Execute(context.Background(), "edit_file", `{"path":"main.go","old":"func main() {}","new":"func main() { print(1) }"}`)
	if err != nil || strings.HasPrefix(got, "ERROR:") {
		t.Fatalf("edit_file = %q, %v", got, err)
	}
	if want := "package main\n\nfunc main() { print(1) }\n"; read() != want {
		t.Errorf("edited file = %q, want %q", read(), want)
	}

	// No match is a tool error, and leaves the file alone.
	before := read()
	got, err = s.Execute(context.Background(), "edit_file", `{"path":"main.go","old":"does not exist","new":"x"}`)
	if err != nil || !strings.HasPrefix(got, "ERROR:") {
		t.Errorf("no-match edit = %q, %v; want an ERROR result", got, err)
	}
	if read() != before {
		t.Error("no-match edit changed the file")
	}

	// More than one match is a tool error too, not a guess.
	dir = tree(t, map[string]string{"dup.txt": "same\nsame\n"})
	s = NewSet(dir, false, nil, nil, nil)
	got, err = s.Execute(context.Background(), "edit_file", `{"path":"dup.txt","old":"same","new":"once"}`)
	if err != nil || !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "2") {
		t.Errorf("ambiguous edit = %q, %v; want an ERROR result naming the count", got, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "dup.txt")); string(b) != "same\nsame\n" {
		t.Errorf("ambiguous edit changed the file to %q", b)
	}
}

func TestNotes(t *testing.T) {
	var got []string
	s := NewSet(t.TempDir(), false, nil, nil, func(note string) error {
		got = append(got, note)
		return nil
	})
	const note = "the tests use -race; note: café\nsecond line"
	if _, err := s.Execute(context.Background(), "notes", `{"note":"the tests use -race; note: café\nsecond line"}`); err != nil {
		t.Fatalf("notes: %v", err)
	}
	if len(got) != 1 || got[0] != note {
		t.Errorf("notes callback got %q, want [%q]", got, note)
	}
	if res, err := s.Execute(context.Background(), "notes", `{"note":""}`); err != nil || !strings.HasPrefix(res, "ERROR:") {
		t.Errorf("empty note = %q, %v; want an ERROR result", res, err)
	}
}

func TestGlobGrep(t *testing.T) {
	dir := tree(t, map[string]string{
		"a.go":     "package a\n\nfunc Foo() {}\n",
		"sub/b.go": "package b\n\nvar x = 1\n",
		"c.txt":    "hello\n",
	})
	s := NewSet(dir, false, nil, nil, nil)

	got, err := s.Execute(context.Background(), "glob", `{"pattern":"*.go"}`)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if got != "a.go" {
		t.Errorf("glob(*.go) = %q, want a.go", got)
	}

	got, err = s.Execute(context.Background(), "glob", `{"pattern":"**/*.go"}`)
	if err != nil {
		t.Fatalf("glob **: %v", err)
	}
	if !strings.Contains(got, "sub/b.go") {
		t.Errorf("glob(**/*.go) = %q, want sub/b.go", got)
	}

	// ** means any depth, not one directory: a deep file the description
	// promises is found.
	deep := tree(t, map[string]string{
		"a.go":                           "package a\n",
		"one/testdata/x.json":            "{}\n",
		"one/two/testdata/deep.json":     "{}\n",
		"one/two/testdata/other.txt":     "no\n",
		"one/two/testdata/nested/z.json": "{}\n",
	})
	ds := NewSet(deep, false, nil, nil, nil)
	got, err = ds.Execute(context.Background(), "glob", `{"pattern":"**/testdata/*.json"}`)
	if err != nil {
		t.Fatalf("glob ** deep: %v", err)
	}
	for _, want := range []string{"one/testdata/x.json", "one/two/testdata/deep.json"} {
		if !strings.Contains(got, want) {
			t.Errorf("glob(**/testdata/*.json) = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "nested/z.json") || strings.Contains(got, "other.txt") {
		t.Errorf("glob(**/testdata/*.json) = %q, want only the .json files directly in a testdata directory", got)
	}

	got, err = s.Execute(context.Background(), "grep", `{"pattern":"func Foo","path":""}`)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(got, "a.go:3:func Foo() {}") {
		t.Errorf("grep(func Foo) = %q, want a.go:3:func Foo() {}", got)
	}

	got, err = s.Execute(context.Background(), "grep", `{"pattern":"package","path":"sub"}`)
	if err != nil {
		t.Fatalf("grep sub: %v", err)
	}
	if !strings.Contains(got, "sub/b.go:1:package b") {
		t.Errorf("grep(package, sub) = %q, want sub/b.go:1:package b", got)
	}
	if strings.Contains(got, "a.go") {
		t.Errorf("grep(package, sub) = %q; it searched outside sub", got)
	}
}

// Bad arguments and unknown tools are results the model can see, not harness
// errors.
func TestBadArguments(t *testing.T) {
	s := NewSet(tree(t, nil), false, nil, nil, nil)
	for _, tc := range []struct{ name, args string }{
		{"read_file", `{`},
		{"read_file", `{"path":""}`},
		{"nope", `{}`},
		{"bash", `{"command":""}`},
	} {
		got, err := s.Execute(context.Background(), tc.name, tc.args)
		if err != nil {
			t.Errorf("%s(%s): harness error %v; want a tool error", tc.name, tc.args, err)
		}
		if !strings.HasPrefix(got, "ERROR:") {
			t.Errorf("%s(%s) = %q; want an ERROR result", tc.name, tc.args, got)
		}
	}
}

// outsideTree is a checkout with links, relative and absolute, to a file and a
// directory outside it, and links that stay inside.
func outsideTree(t *testing.T) (dir, outside string) {
	t.Helper()
	outside = tree(t, map[string]string{"secret.txt": "SECRET-OUTSIDE\n"})
	dir = tree(t, map[string]string{"in.txt": "inside\n", "real/f.txt": "deep\n"})
	rel := func(target string) string {
		r, err := filepath.Rel(dir, target)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, target := range map[string]string{
		"rel-file": rel(filepath.Join(outside, "secret.txt")),
		"abs-file": filepath.Join(outside, "secret.txt"),
		"rel-dir":  rel(outside),
		"abs-dir":  outside,
		"in-file":  "in.txt",
		"in-dir":   "real",
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir, outside
}

// run is a tool call that must not be a harness error.
func run(t *testing.T, s *Set, tool, args string) string {
	t.Helper()
	got, err := s.Execute(context.Background(), tool, args)
	if err != nil {
		t.Fatalf("%s(%s): %v", tool, args, err)
	}
	return got
}

// A link that leads out of the checkout, by any way, is refused by every file
// tool, and nothing outside is read or changed.
func TestLinksOutOfTheDirAreRefused(t *testing.T) {
	dir, outside := outsideTree(t)
	s := NewSet(dir, false, nil, nil, nil)
	refused := func(what, got string) {
		t.Helper()
		if !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "leads outside the repository") {
			t.Errorf("%s = %q, want an error that says it leads outside the repository", what, got)
		}
		if strings.Contains(got, "SECRET-OUTSIDE") {
			t.Errorf("%s shows the outside file: %q", what, got)
		}
	}
	for _, p := range []string{"rel-file", "abs-file", "rel-dir/secret.txt", "abs-dir/secret.txt"} {
		refused("read_file "+p, run(t, s, "read_file", `{"path":"`+p+`"}`))
		refused("write_file "+p, run(t, s, "write_file", `{"path":"`+p+`","content":"changed"}`))
		refused("edit_file "+p, run(t, s, "edit_file", `{"path":"`+p+`","old":"SECRET","new":"changed"}`))
	}
	refused("write_file in a linked directory", run(t, s, "write_file", `{"path":"abs-dir/new/x.txt","content":"new"}`))
	refused("grep in a linked directory", run(t, s, "grep", `{"pattern":"SECRET","path":"rel-dir"}`))

	// A search of the whole checkout does not read through them.
	for _, got := range []string{
		run(t, s, "grep", `{"pattern":"SECRET"}`),
		run(t, s, "glob", `{"pattern":"rel-dir/*"}`),
		run(t, s, "glob", `{"pattern":"abs-dir/*"}`),
		run(t, s, "glob", `{"pattern":"**/secret.txt"}`),
	} {
		if strings.Contains(got, "SECRET") || strings.Contains(got, "secret.txt") {
			t.Errorf("a search reached outside the checkout: %q", got)
		}
	}

	if got := readFileT(t, filepath.Join(outside, "secret.txt")); got != "SECRET-OUTSIDE\n" {
		t.Errorf("the outside file is %q", got)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Errorf("outside has %v, %v; want only secret.txt", entries, err)
	}
}

// A link to a path inside the checkout works as it did.
func TestLinksInsideTheDirWork(t *testing.T) {
	dir, _ := outsideTree(t)
	s := NewSet(dir, false, nil, nil, nil)
	if got := run(t, s, "read_file", `{"path":"in-file"}`); got != "inside\n" {
		t.Errorf("read_file(in-file) = %q", got)
	}
	if got := run(t, s, "read_file", `{"path":"in-dir/f.txt"}`); got != "deep\n" {
		t.Errorf("read_file(in-dir/f.txt) = %q", got)
	}
	if got := run(t, s, "edit_file", `{"path":"in-file","old":"inside","new":"changed"}`); got != "edited in-file" {
		t.Errorf("edit_file(in-file) = %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, "in.txt")); got != "changed\n" {
		t.Errorf("in.txt = %q", got)
	}
	if got := run(t, s, "write_file", `{"path":"in-dir/g.txt","content":"g"}`); !strings.HasPrefix(got, "wrote ") {
		t.Errorf("write_file(in-dir/g.txt) = %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, "real", "g.txt")); got != "g" {
		t.Errorf("real/g.txt = %q", got)
	}
	if got := run(t, s, "glob", `{"pattern":"in-dir/*"}`); got != "in-dir/f.txt\nin-dir/g.txt" {
		t.Errorf("glob(in-dir/*) = %q", got)
	}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
