package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

func TestCommands(t *testing.T) {
	t.Run("init", func(t *testing.T) {
		f := newFixture(t)
		t.Setenv("BOB_API_KEY", testKey)
		f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Final: `{"gates":[{"command":"go build ./...","source":"go.mod"}]}`}}})
		if err := os.Remove(filepath.Join(f.owner, ".factory.yml")); err != nil {
			t.Fatal(err)
		}
		f.want(0, "init", "--profile", "litellm")
		contains(t, readFile(t, filepath.Join(f.owner, ".factory.yml")), "  # from go.mod\n  - go build ./...\n")
	})
	t.Run("add", func(t *testing.T) {
		f := newFixture(t)
		const feature = "retry downloads\n\nAll of them."
		r := f.want(0, "add", feature)
		contains(t, r.stdout, "job 1", "retry downloads", "`factory plan`")
		if j := f.job(1); j.Stage != job.Queued || j.Feature != feature {
			t.Errorf("job = %+v", j)
		}
		f.want(0, "add", "--", "-race for all tests")
		if j := f.job(2); j.Feature != "-race for all tests" {
			t.Errorf("job = %+v", j)
		}
	})
	t.Run("plan", func(t *testing.T) {
		f := newFixture(t)
		t.Setenv("BOB_API_KEY", testKey)
		f.bobs()
		f.want(0, "add", "retry downloads")
		r := f.want(0, "plan")
		contains(t, r.stdout, "job 1", f.path(1, "plan.md"))
		if j := f.job(1); j.Stage != job.PlanReady {
			t.Errorf("job = %+v", j)
		}
		contains(t, f.want(0, "plan").stdout, "nothing to do")
	})
	t.Run("show", func(t *testing.T) {
		f := newFixture(t)
		f.add("retry downloads", job.PlanReady)
		contains(t, f.want(0, "show", "1").stdout, planText("retry downloads"))
		oneLineWith(t, f.want(1, "show", "9").stderr, "job 9", "`factory status`")
	})
	t.Run("approve", func(t *testing.T) {
		f := newFixture(t)
		for range 3 {
			f.add("retry downloads", job.PlanReady)
		}
		writeFile(t, f.path(2, "plan.md"), "# no plan\n\nat all\n")
		r := f.want(1, "approve", "1", "2", "9", "3")
		for id, want := range map[int]job.Stage{1: job.Approved, 2: job.PlanReady, 3: job.Approved} {
			if j := f.job(id); j.Stage != want {
				t.Errorf("job %d is %s, want %s", id, j.Stage, want)
			}
		}
		contains(t, r.stdout, "job 1: approved", "job 3: approved")
		lines := strings.SplitAfter(r.stderr, "\n")
		if len(lines) != 3 || lines[2] != "" {
			t.Fatalf("want one line for each failure:\n%s", r.stderr)
		}
		contains(t, lines[0], "job 2", f.path(2, "plan.md"), "`factory approve 2`")
		contains(t, lines[1], "job 9", "`factory status`")
		writeFile(t, f.path(2, "plan.md"), planText("T"))
		f.want(0, "approve", "2")
		// Approved, and not started yet.
		oneLineWith(t, f.want(1, "approve", "2").stderr, "job 2", "already approved", "`factory run`")
		writeFile(t, f.path(2, "plan.md"), "# no plan\n\nat all\n")
		oneLineWith(t, f.want(1, "approve", "2").stderr, "job 2", "`factory approve 2`")
		writeFile(t, f.path(2, "plan.md"), planText("Changed"))
		contains(t, f.want(0, "approve", "2").stdout, "job 2: approved")
	})
	t.Run("reject", func(t *testing.T) {
		f := newFixture(t)
		f.add("retry downloads", job.PlanReady)
		contains(t, f.want(0, "reject", "1", "too vague").stdout, "job 1: rejected", "`factory plan`")
		if j := f.job(1); j.Stage != job.Queued || j.RejectReason != "too vague" {
			t.Errorf("job = %+v", j)
		}
		oneLineWith(t, f.want(1, "reject", "1", "again").stderr, "job 1", "`factory plan`")
	})
	t.Run("run", func(t *testing.T) {
		f := newFixture(t)
		t.Setenv("BOB_API_KEY", testKey)
		contains(t, f.want(0, "run").stdout, "nothing to do", "`factory status`")
		f.bobs()
		f.forge("OPEN")
		f.want(0, "add", "retry downloads")
		f.want(0, "plan")
		f.want(0, "approve", "1")
		contains(t, f.want(0, "run").stdout, prURL(1))
		if j := f.job(1); j.Stage != job.PROpen {
			t.Errorf("job = %+v", j)
		}
	})
	t.Run("rework", func(t *testing.T) {
		f := newFixture(t)
		f.add("retry downloads", job.Stuck, func(j *job.Job) { j.Next = job.Stage(job.PhaseNext) })
		f.add("retry downloads", job.Stuck, func(j *job.Job) { j.Next = job.Stage(job.PhaseNext) })
		contains(t, f.want(0, "rework", "1").stdout, "job 1", "`factory run`")
		f.want(0, "rework", "2", "-use a timer")
		if j := f.job(1); j.Stage != job.Rework || len(j.Notes) != 0 {
			t.Errorf("job = %+v", j)
		}
		if j := f.job(2); j.Stage != job.Rework || !slices.Equal(j.Notes, []string{"-use a timer"}) {
			t.Errorf("job = %+v", j)
		}
		oneLineWith(t, f.want(1, "rework", "1").stderr, "job 1", "`factory run`")
	})
	t.Run("status", func(t *testing.T) {
		f := newFixture(t)
		f.forge("MERGED")
		f.add("retry downloads", job.PROpen, func(j *job.Job) { j.PRURL = prURL(1) })
		contains(t, f.want(0, "status").stdout, "retry downloads  done")
		if j := f.job(1); j.Stage != job.Done {
			t.Errorf("job = %+v", j)
		}
	})
	t.Run("drop", func(t *testing.T) {
		f := newFixture(t)
		f.add("retry downloads", job.PlanReady)
		writeFile(t, f.path(1, "task/file"), "")
		contains(t, f.want(0, "drop", "1").stdout, "job 1: dropped")
		if j := f.job(1); j.Stage != job.Dropped || exists(f.path(1, "task")) {
			t.Errorf("job = %+v", j)
		}
		oneLineWith(t, f.want(1, "drop", "9").stderr, "job 9", "`factory status`")
	})
	t.Run("legacy job file", func(t *testing.T) {
		f := newFixture(t)
		f.add("retry downloads", job.Stuck, func(j *job.Job) { j.Next = job.Stage(job.PhaseNext) })
		// The bob-CLI factory wrote a fractional Bobcoin figure, and its own
		// BuilderCost and BuilderTask, which this harness does not have.
		writeFile(t, f.path(1, "job.json"), `{
  "ID": 1,
  "Slug": "retry-downloads",
  "Feature": "retry downloads",
  "Stage": "stuck",
  "Next": "building",
  "Cost": 4.1,
  "CostBudget": 20,
  "BuilderTask": "",
  "BuilderCost": 4.1,
  "Branch": "factory/1-retry-downloads",
  "Created": "2025-01-01T00:00:00Z"
}
`)
		// It reads, and the Bobcoins are zeroed: they are not tokens.
		j := f.job(1)
		if j.Cost != 0 {
			t.Errorf("legacy job cost = %d, want 0", j.Cost)
		}
		// It lists, so status does not fail on the old file.
		contains(t, f.want(0, "status").stdout, "retry downloads")
		// Drop reads and saves it too, so it works on an old job.
		contains(t, f.want(0, "drop", "1").stdout, "job 1: dropped")
		if j := f.job(1); j.Stage != job.Dropped || j.Cost != 0 {
			t.Errorf("dropped legacy job = %+v", j)
		}
		// The next save is in the new format: integer tokens, and none of the
		// bob-CLI fields.
		data := readFile(t, f.path(1, "job.json"))
		if strings.Contains(data, "BuilderCost") || strings.Contains(data, "BuilderTask") || strings.Contains(data, "CostBudget") {
			t.Errorf("the job was not saved in the new format:\n%s", data)
		}
	})
}

func TestWrongArguments(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.PlanReady)
	t.Setenv("BOB_API_KEY", testKey)
	for _, args := range [][]string{
		{}, {"unknown"}, {"-x"}, {""},
		{"init", "x"}, {"init", "-x"}, {"init", "--bogus"}, {"init", "--local", "extra"},
		{"init", "--language", "go"}, {"init", "--profile", "x"}, {"init", "--profile", ""},
		{"skill", "x"},
		{"add"}, {"add", ""}, {"add", " \n"}, {"add", "two", "words"}, {"add", "-x"},
		{"add", "--after", "x", "y"}, {"add", "--after", "0", "y"}, {"add", "--after", "1"}, {"plan", "--after", "1"},
		{"plan", "1"}, {"run", "1"}, {"status", "1"}, {"run", "-v"},
		{"show"}, {"show", "0"}, {"show", "-1"}, {"show", "x"}, {"show", "01"}, {"show", "+1"}, {"show", "1", "2"},
		{"show", "99999999999999999999"}, {"show", "1.0"}, {"show", ""},
		{"approve"}, {"approve", "1", "x"}, {"approve", "1", "0"},
		{"publish"}, {"publish", "1", "x"}, {"publish", "1", "0"},
		{"reject"}, {"reject", "1"}, {"reject", "1", " "}, {"reject", "x", "why"}, {"reject", "1", "two", "words"},
		{"rework"}, {"rework", "x"}, {"rework", "1", "two", "words"},
		{"drop"}, {"drop", "x"}, {"drop", "1", "2"},
	} {
		r := f.factory(args...)
		if r.code != 2 || r.stdout != "" || !strings.Contains(r.stderr, "usage: factory") {
			t.Errorf("factory %q: %v", args, r)
		}
		if strings.HasPrefix(r.stderr, "usage:") && len(args) > 0 {
			t.Errorf("factory %q does not say what is wrong:\n%s", args, r.stderr)
		}
	}
	if j := f.job(1); j.Stage != job.PlanReady || exists(f.path(2, "job.json")) {
		t.Errorf("a command with wrong arguments has done something: %+v", j)
	}
}

func TestHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}} {
		r := runMain(t.Context(), args...)
		if r.code != 0 || r.stderr != "" {
			t.Errorf("factory %q: %v", args, r)
		}
		for _, command := range []string{"init", "skill", `add [--after <id>] "<feature>"`, "plan", "show <id>", "approve <id>...", `reject <id> "<why>"`, "run", "publish <id>...", `rework <id> ["note"]`, "status", "drop <id>"} {
			contains(t, r.stdout, "factory "+command)
		}
	}
	r := runMain(t.Context(), "approve", "-h")
	if r.code != 0 || r.stderr != "" || !strings.HasPrefix(r.stdout, "usage: factory approve <id>...") {
		t.Errorf("%v", r)
	}
}

// The help of every command starts in the same column.
func TestHelpAligned(t *testing.T) {
	text := usage()
	column := -1
	for _, c := range commands {
		i := slices.IndexFunc(strings.Split(text, "\n"), func(l string) bool { return strings.HasPrefix(l, "  "+c.usage()+" ") })
		if i < 0 {
			t.Fatalf("no line for %s:\n%s", c.name, text)
		}
		line := strings.Split(text, "\n")[i]
		at := len(line) - len(c.help)
		if !strings.HasSuffix(line, " "+c.help) || at <= len("  "+c.usage()) {
			t.Errorf("%q", line)
		}
		if column >= 0 && at != column {
			t.Errorf("the help of %s starts at %d, not %d:\n%s", c.name, at, column, text)
		}
		column = at
	}
}

func TestOutsideARepo(t *testing.T) {
	f := newFixture(t)
	t.Setenv("BOB_API_KEY", testKey)
	dir := t.TempDir()
	t.Chdir(dir)
	all := [][]string{{"init"}, {"add", "x"}, {"plan"}, {"show", "1"}, {"approve", "1"}, {"reject", "1", "x"}, {"run"}, {"publish", "1"}, {"rework", "1"}, {"status"}, {"drop", "1"}}
	for _, args := range all {
		r := f.want(1, args...)
		oneLineWith(t, r.stderr, "not in the working tree of a git repository")
	}
	git(t, dir, "init", "--quiet")
	for _, args := range all[1:] {
		r := f.want(1, args...)
		oneLineWith(t, r.stderr, "no remote named origin")
	}
	if exists(filepath.Join(f.state, "factory")) {
		t.Error("there is a job store")
	}
	if n := len(f.gw.Calls()); n != 0 {
		t.Errorf("%d gateway calls", n)
	}
}

func TestAnywhereInTheRepo(t *testing.T) {
	f := newFixture(t)
	sub := filepath.Join(f.owner, "a", "b")
	writeFile(t, filepath.Join(sub, "file"), "")
	linked := filepath.Join(filepath.Dir(f.owner), "linked")
	git(t, f.owner, "worktree", "add", "--quiet", "--detach", linked)
	f.want(0, "add", "from the top")
	t.Chdir(sub)
	f.want(0, "add", "from a directory")
	t.Chdir(linked)
	f.want(0, "add", "from a worktree")
	contains(t, f.want(0, "status").stdout, "1   from the top", "2   from a directory", "3   from a worktree")
}

// Where jobs are kept, if the environment does not say it.
func TestDefaultStateDirectory(t *testing.T) {
	f := newFixture(t)
	for _, dir := range []string{"", "not/absolute"} {
		t.Setenv("XDG_STATE_HOME", dir)
		f.want(0, "add", "retry downloads")
	}
	f.state = filepath.Join(os.Getenv("HOME"), ".local", "state")
	if f.job(2).Feature != "retry downloads" {
		t.Error("the jobs are somewhere else")
	}
	if exists("not") {
		t.Error("a relative XDG_STATE_HOME was used")
	}
}

func TestLocalConfigDir(t *testing.T) {
	home, config := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", config)
	if got, err := localConfigDir("repo-0a1b2c3d"); err != nil || got != filepath.Join(config, "factory", "repo-0a1b2c3d") {
		t.Errorf("localConfigDir = %q, %v", got, err)
	}
	// A relative one is to be ignored, as for XDG_STATE_HOME.
	for _, dir := range []string{"", "not/absolute"} {
		t.Setenv("XDG_CONFIG_HOME", dir)
		if got, err := localConfigDir("repo-0a1b2c3d"); err != nil || got != filepath.Join(home, ".config", "factory", "repo-0a1b2c3d") {
			t.Errorf("XDG_CONFIG_HOME=%q: localConfigDir = %q, %v", dir, got, err)
		}
	}
}

// The last line of show names the config that the job uses now.
func TestShowNamesTheConfig(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.PlanReady)
	last := func() string {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(f.want(0, "show", "1").stdout), "\n")
		return lines[len(lines)-1]
	}
	if got := last(); got != "config: .factory.yml on origin/main" {
		t.Errorf("last line %q", got)
	}
	path := filepath.Join(f.localDir(), "factory.yml")
	writeFile(t, path, testConfig)
	if got := last(); got != "config: "+path {
		t.Errorf("last line %q, want config: %s", got, path)
	}
}

// If the config cannot be named, show says so, and still succeeds.
func TestShowWhenTheConfigHasNoName(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.PlanReady)
	writeFile(t, filepath.Join(f.owner, ".factory.yml"), "base: [unclosed\n")
	r := f.want(0, "show", "1")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "config: unknown (") || !strings.HasSuffix(last, ")") || strings.Contains(last, "`factory ") {
		t.Errorf("last line %q", last)
	}
	if r.stderr != "" {
		t.Errorf("stderr = %q", r.stderr)
	}
}

// Each command that reads a local config says so once, however many jobs it
// works on.
func TestUsesLocalConfigOnce(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.localDir(), "factory.yml")
	writeFile(t, path, testConfig)
	f.bobs()
	f.forge("OPEN")
	t.Setenv("BOB_API_KEY", testKey)
	f.want(0, "add", "retry downloads")
	f.want(0, "add", "retry uploads")
	for _, args := range [][]string{{"plan"}, {"approve", "1", "2"}, {"run"}} {
		r := f.want(0, args...)
		if n := strings.Count(r.stdout, "using config "+path+"\n"); n != 1 || strings.Count(r.stdout, "using config") != 1 {
			t.Errorf("factory %q says the config %d times:\n%s", args, n, r.stdout)
		}
	}
	if j := f.job(2); j.Stage != job.PROpen || !strings.HasPrefix(j.ConfigHash, "local:") {
		t.Errorf("job = %+v", j)
	}
}

func TestStatusTable(t *testing.T) {
	f := newFixture(t)
	f.forge("OPEN")
	fakebin.GHScript(t, []fakebin.GHRule{{Match: "pr view", Responses: []fakebin.GHResponse{{Stdout: `{"state":"OPEN"}`}}}})
	// The sample starts with job 7.
	if err := os.MkdirAll(f.path(6, ""), 0o700); err != nil {
		t.Fatal(err)
	}
	at := func(pass int, cost float64) func(*job.Job) {
		return func(j *job.Job) { j.Pass, j.Cost = pass, tokens(cost) }
	}
	f.add("retry attach script download", job.PROpen, at(2, 4.1), func(j *job.Job) { j.PRURL = prURL(7) })
	f.add("pagination for hosts", job.PlanReady, at(0, 0.3))
	f.add("cluster name validation", job.Working, at(1, 1.9), func(j *job.Job) { j.Phase = job.PhaseReview })
	f.add("parallel VSI delete", job.Stuck, at(2, 6.2))
	r := f.want(0, "status")
	const want = `ID  FEATURE                       STAGE                     PASS  COST  NEEDS YOU
7   retry attach script download  pr-open                   2     4100  review PR
8   pagination for hosts          plan-ready                -     300   approve plan
9   cluster name validation       working (pass 1, review)  1     1900
10  parallel VSI delete           stuck                     2     6200  read stuck.md
`
	if r.stdout != want || r.stderr != "" {
		t.Errorf("want\n%s\ngot %v", want, r)
	}
}

// A job can wait until another is merged, if that one can still be.
func TestAddAfter(t *testing.T) {
	f := newFixture(t)
	f.add("first", job.PROpen)
	f.add("merged", job.Done)
	f.add("dropped", job.Dropped)
	f.add("closed", job.Closed)
	r := f.want(0, "add", "--after", "1", "second")
	contains(t, r.stdout, "job 5", "second", "job 1 is merged")
	if j := f.job(5); j.After != 1 || j.Stage != job.Queued || j.Feature != "second" {
		t.Errorf("job = %+v", j)
	}
	f.want(0, "add", "--after", "2", "--", "-race after a merged one")
	if j := f.job(6); j.After != 2 || j.Feature != "-race after a merged one" {
		t.Errorf("job = %+v", j)
	}
	for id, want := range map[string]string{"9": "no job 9", "3": "job 3 was dropped", "4": "job 4 was closed"} {
		oneLineWith(t, f.want(1, "add", "--after", id, "third").stderr, want)
	}
	if exists(f.path(7, "")) {
		t.Error("a job was queued")
	}
}

// status and show say what a queued job waits for.
func TestStatusShowsTheWait(t *testing.T) {
	f := newFixture(t)
	f.add("first", job.Approved)
	f.add("gone", job.Dropped)
	f.want(0, "add", "--after", "1", "second")
	f.add("never", job.Queued, func(j *job.Job) { j.After = 2 })
	r := f.want(0, "status")
	lines := strings.Split(r.stdout, "\n")
	if len(lines) < 5 {
		t.Fatalf("status:\n%s", r.stdout)
	}
	contains(t, lines[3], "second", "queued (after job 1)")
	contains(t, lines[4], "never", "queued (after job 2)", "job 2 was dropped: drop this one, or add it again")
	contains(t, f.want(0, "show", "3").stdout, "queued (after job 1)")
	contains(t, f.want(0, "show", "4").stdout, "job 2 was dropped")
}

func TestStatusWithoutJobs(t *testing.T) {
	f := newFixture(t)
	contains(t, f.want(0, "status").stdout, "no jobs", "`factory add")
}

func TestStatusFeatureIsOnePlainLine(t *testing.T) {
	f := newFixture(t)
	f.add("\x1b[31mred\x1b]0;title\x07 é\u202e\u0085end\nsecond line", job.Approved)
	f.add("x", job.Approved)
	got := f.want(0, "status").stdout
	for _, r := range got {
		if r != '\n' && isControl(r) {
			t.Errorf("%q in the table", r)
		}
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 4 || lines[1] != "1   [31mred]0;title é end  approved  -     0" {
		t.Errorf("got\n%s", got)
	}
	if strings.Index(lines[2], "approved") != strings.Index(strings.ReplaceAll(lines[1], "é", "e"), "approved") {
		t.Errorf("the columns are not aligned:\n%s", got)
	}
}

func TestStatusWithoutGH(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.PROpen, func(j *job.Job) { j.PRURL = prURL(1) })
	path, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path)
	r := f.want(0, "status")
	if !strings.HasPrefix(r.stdout, "ID  FEATURE") || !strings.Contains(r.stdout, "review PR") {
		t.Errorf("%v", r)
	}
	contains(t, r.stderr, "warning: job 1", "gh")
}

type full struct{}

func (full) Write([]byte) (int, error) { return 0, errors.New("the disk is full") }

func TestOutputFails(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Approved)
	var stderr bytes.Buffer
	if code := Main(t.Context(), []string{"status"}, full{}, &stderr); code != 1 {
		t.Errorf("exit code %d", code)
	}
	oneLineWith(t, stderr.String(), "the disk is full")
}

func TestStatusWhenTheStoreFails(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Approved)
	writeFile(t, f.path(1, "job.json"), "{")
	contains(t, f.want(1, "status").stderr, f.path(1, "job.json"))
}

func TestWorksWhileARunIsActive(t *testing.T) {
	f := newFixture(t)
	f.add("being built", job.Working)
	f.add("second", job.PlanReady)
	f.add("third", job.PlanReady)
	f.add("fourth", job.Stuck, func(j *job.Job) { j.Next = job.Stage(job.PhaseNext) })
	f.add("fifth", job.PlanReady)
	release, err := f.store().LockRun()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	h, err := f.store().Acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()

	f.want(0, "add", "sixth")
	contains(t, f.want(0, "show", "1").stdout, "being built")
	f.want(0, "approve", "2")
	f.want(0, "reject", "3", "why")
	f.want(0, "rework", "4")
	f.want(0, "drop", "5")
	contains(t, f.want(0, "status").stdout, "being built", "sixth")
	oneLineWith(t, f.want(1, "drop", "1").stderr, "job 1", "in use", "`factory status`")

	t.Setenv("BOB_API_KEY", testKey)
	oneLineWith(t, f.want(1, "run").stderr, "another factory run is active")
}

func TestShow(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Stuck, func(j *job.Job) {
		j.Pass, j.Cost, j.PRURL = 2, tokens(1.5), prURL(1)
		j.Notes = []string{"use a timer", "mind the\nretry path"}
	})
	for name, content := range map[string]string{
		"plan.previous.md":                 "the plan before the manager's",
		"stuck.md":                         "why it is stuck",
		"passes/1/worker-1.md":             "worked the first time",
		"passes/1/worker-2.md":             "worked beside it",
		"passes/1/findings.md":             "findings of pass 1",
		"passes/1/integrity.md":            "integrity of pass 1",
		"passes/2/gates/checks.json":       "[]",
		"passes/2/gates/1.log":             "output of check 1",
		"passes/2/gates/2.log":             "output of check 2",
		"passes/2/gates/10.log":            "output of check 10",
		"passes/2/review-spec.md":          "review by spec",
		"passes/10/findings.md":            "findings of pass 10",
		"passes/2/worker-1.jsonl":          "the log of Bob",
		"task/passes/1/findings.md":        "from the task repository",
		"verify/spec.md":                   "from the checkout",
		"passes/2/gates/planted/secret.md": "planted",
	} {
		writeFile(t, f.path(1, name), content)
	}
	got := f.want(0, "show", "1").stdout
	at := 0
	for _, want := range []string{
		f.path(1, "plan.md"), "# retry downloads",
		f.path(1, "plan.previous.md"), "the plan before the manager's",
		f.path(1, "stuck.md"), "why it is stuck",
		f.path(1, "passes/1/worker-1.md"), "worked the first time", f.path(1, "passes/1/worker-2.md"), "worked beside it",
		f.path(1, "passes/1/findings.md"), "findings of pass 1",
		f.path(1, "passes/1/integrity.md"), "integrity of pass 1",
		f.path(1, "passes/2/gates/checks.json"), f.path(1, "passes/2/gates/1.log"), "output of check 1", "output of check 2", "output of check 10",
		f.path(1, "passes/2/review-spec.md"), "review by spec",
		f.path(1, "passes/10/findings.md"), "findings of pass 10",
		"stuck", "pass 2", "cost 1500 tokens", prURL(1),
		"notes the job reads next:", "- use a timer", "- mind the retry path",
		f.path(1, ""),
	} {
		i := strings.Index(got[at:], want)
		if i < 0 {
			t.Fatalf("no %q after the first %d bytes of:\n%s", want, at, got)
		}
		at += i + len(want)
	}
	for _, not := range []string{"the log of Bob", "from the task repository", "from the checkout", "planted"} {
		if strings.Contains(got, not) {
			t.Errorf("it shows %q", not)
		}
	}
}

// After the plan's path, show tells how each gate of the plan is at the base,
// what the plan chose for it, and how it did in the last run.
func TestShowPrintsTheGates(t *testing.T) {
	f := newFixture(t)
	const base = "0123456789abcdef0123456789abcdef01234567"
	gates := "## Gates\n- `true`: green at base, must pass\n- `false`: red at base, not this task: it fails on main\n"
	planMD := strings.Replace(planText("retry downloads"), "## Gates\n- `true`: green at base, must pass\n", gates, 1)
	f.add("retry downloads", job.Working, func(j *job.Job) { j.GatesBase = base })
	writeFile(t, f.path(1, "plan.md"), planMD)
	writeFile(t, f.path(1, "passes/1/gates/checks.json"), `[{"command":"true","exitCode":0},{"command":"false","exitCode":1}]`)
	// The newest pass has not run its gates yet.
	writeFile(t, f.path(1, "passes/2/worker-1.md"), "worked again")

	// The rows of the table, which is between the plan's path and its text.
	table := func() [][]string {
		t.Helper()
		got := f.want(0, "show", "1").stdout
		start := strings.Index(got, "==> "+f.path(1, "plan.md")+"\n")
		end := strings.Index(got, "# retry downloads")
		if start < 0 || end < start {
			t.Fatalf("no plan in:\n%s", got)
		}
		var rows [][]string
		for line := range strings.Lines(got[start:end]) {
			if !strings.Contains(line, " | ") {
				continue
			}
			cells := strings.Split(line, " | ")
			for i := range cells {
				cells[i] = strings.TrimSpace(cells[i])
			}
			rows = append(rows, cells)
		}
		return rows
	}
	header := []string{"gate", "at base (" + base[:12] + ")", "choice", "last run"}
	want := [][]string{header,
		{"`true`", "green", "must pass", "passed"},
		{"`false`", "red", "not this task: it fails on main", "failed"},
	}
	if got := table(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rows = %q, want %q", got, want)
	}

	// Before any gate has run, the last run is not known.
	if err := os.RemoveAll(f.path(1, "passes")); err != nil {
		t.Fatal(err)
	}
	want = [][]string{header,
		{"`true`", "green", "must pass", "-"},
		{"`false`", "red", "not this task: it fails on main", "-"},
	}
	if got := table(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

// Before approval, the choices for the red gates are the planner's proposal,
// and show says so under the table. After it, they are the owner's.
func TestShowSaysTheChoicesAreProposed(t *testing.T) {
	const proposed = "the planner proposed these choices; change them in plan.md before approving"
	gates := "## Gates\n- `true`: green at base, must pass\n- `false`: red at base, not this task: it fails on main\n"
	planMD := strings.Replace(planText("retry downloads"), "## Gates\n- `true`: green at base, must pass\n", gates, 1)
	for _, c := range []struct {
		stage job.Stage
		want  bool
	}{{job.PlanReady, true}, {job.Working, false}} {
		f := newFixture(t)
		f.add("retry downloads", c.stage)
		writeFile(t, f.path(1, "plan.md"), planMD)
		got := f.want(0, "show", "1").stdout
		start := strings.Index(got, "==> "+f.path(1, "plan.md")+"\n")
		end := strings.Index(got, "# retry downloads")
		if start < 0 || end < start {
			t.Fatalf("no plan in:\n%s", got)
		}
		if strings.Contains(got[start:end], proposed) != c.want {
			t.Errorf("%s: the table says %q: %v, want %v:\n%s", c.stage, proposed, !c.want, c.want, got[start:end])
		}
	}
}

func TestShowWithoutAPlan(t *testing.T) {
	f := newFixture(t)
	f.want(0, "add", "retry downloads\n\nAll of them.")
	contains(t, f.want(0, "show", "1").stdout, "no plan yet", "`factory plan`", "All of them.")
}

func TestShowIsCleaned(t *testing.T) {
	f := newFixture(t)
	f.add("x", job.PlanReady)
	writeFile(t, f.path(1, "plan.md"), "# a\x1b[2J\x1b]52;c;aGk=\x07b\r\n\tc\x00\x7f\u009b\u202e\xff é\rover\n")
	got := f.want(0, "show", "1").stdout
	for _, r := range got {
		if r != '\n' && r != '\t' && isControl(r) {
			t.Errorf("%q in %q", r, got)
		}
	}
	contains(t, got, "# a\ufffd[2J\ufffd]52;c;aGk=\ufffdb\n\tc\ufffd\ufffd\ufffd\ufffd\ufffd é\ufffdover\n")
}

func TestShowOfALargeFile(t *testing.T) {
	f := newFixture(t)
	f.add("x", job.Stuck)
	var b strings.Builder
	for n := range 200_000 {
		fmt.Fprintf(&b, "line %d é\n", n)
	}
	path := f.path(1, "passes/1/gates/1.log")
	writeFile(t, path, b.String())
	got := f.want(0, "show", "1").stdout
	if len(got) > 2*maxShown || strings.Contains(got, "line 1 ") || !strings.Contains(got, "line 199999 é\n") {
		t.Errorf("%d bytes", len(got))
	}
	contains(t, got, "only the end", path)
	if strings.Contains(got, "\ufffd") {
		t.Error("a character was cut in two")
	}
}

func TestShowOfALargeLine(t *testing.T) {
	f := newFixture(t)
	f.add("x", job.Stuck)
	writeFile(t, f.path(1, "stuck.md"), strings.Repeat("\u00e9", maxShown)+"!the end\n\n")
	got := f.want(0, "show", "1").stdout
	contains(t, got, "only the end", "\u00e9\u00e9!the end\n")
	if strings.Contains(got, "\uFFFD") {
		t.Error("a character was cut in two")
	}
}

// Whatever a file of a job has become, show neither waits for it nor fails.
func TestShowSkipsWhatIsNoFile(t *testing.T) {
	f := newFixture(t)
	f.add("x", job.PlanReady)
	mkfifo(t, f.path(1, "stuck.md"))
	if err := os.MkdirAll(f.path(1, "passes/1/findings.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	done := make(chan result, 1)
	go func() { done <- runMain(t.Context(), "show", "1") }()
	select {
	case r := <-done:
		if r.code != 0 || !strings.Contains(r.stdout, planText("x")) {
			t.Errorf("%v", r)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("show waits")
	}
}

// What the engine says has text of Bob, gh and git in it.
func TestWhatTheEngineSaysIsCleaned(t *testing.T) {
	f := newFixture(t)
	t.Setenv("BOB_API_KEY", testKey)
	f.team([]answer{{Final: `{"failures": {}, "stuck": "no \u001b[31mway\u0007"}`}})
	f.want(0, "add", "re\x1b[31mtry")
	f.want(0, "plan")
	f.want(0, "approve", "1")
	got := f.want(0, "run").stdout
	contains(t, got, "stuck: no \ufffd[31mway\ufffd", "re\ufffd[31mtry")
	fakebin.GHScript(t, []fakebin.GHRule{{Match: "pr view", Responses: []fakebin.GHResponse{{Stderr: "gh \x1b[31msays", Exit: 1}}}})
	f.add("x", job.PROpen, func(j *job.Job) { j.PRURL = prURL(2) })
	warned := f.want(0, "status")
	contains(t, warned.stderr, "gh ", "[31msays")
	failed := f.want(1, "rework", "2")
	oneLineWith(t, failed.stderr, "[31msays", "`factory rework 2`")
	if all := got + warned.stdout + warned.stderr + failed.stderr; strings.ContainsAny(all, "\x1b\x07") {
		t.Errorf("not cleaned: %q", all)
	}
}

func TestMissingKey(t *testing.T) {
	for name, set := range map[string]func(*testing.T){
		"unset": func(*testing.T) {},
		"empty": func(t *testing.T) { t.Setenv("BOB_API_KEY", "") },
		"blank": func(t *testing.T) { t.Setenv("BOB_API_KEY", " \n") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.add("queued", job.Queued)
			f.add("approved", job.Approved)
			set(t)
			before := []job.Job{f.job(1), f.job(2)}
			for _, command := range []string{"plan", "run"} {
				r := f.want(3, command)
				oneLineWith(t, r.stderr, "BOB_API_KEY", "`factory "+command+"`")
				if r.stdout != "" {
					t.Errorf("%v", r)
				}
			}
			if len(f.bobCalls()) > 0 {
				t.Error("Bob was started")
			}
			for i, j := range before {
				if got := f.job(i + 1); got.Stage != j.Stage || !got.Created.Equal(j.Created) {
					t.Errorf("job %d is %+v, was %+v", i+1, got, j)
				}
			}
			if exists(filepath.Join(filepath.Dir(f.path(1, "")), "run.lock")) || exists(f.path(1, "task")) {
				t.Error("the run was locked, or a job begun")
			}
			f.want(0, "add", "another")
			f.want(0, "show", "1")
			f.want(0, "status")
			f.want(0, "drop", "1")
			f.add("to approve", job.PlanReady)
			f.want(0, "approve", "4")
			f.add("to reject", job.PlanReady)
			f.want(0, "reject", "5", "why")
			f.add("to rework", job.Stuck, func(j *job.Job) { j.Next = job.Stage(job.PhaseNext) })
			f.want(0, "rework", "6")
		})
	}
}

func TestRunHaltExit(t *testing.T) {
	f := newFixture(t)
	t.Setenv("BOB_API_KEY", testKey)
	f.bobs()
	f.want(0, "add", "retry downloads")
	f.want(0, "plan")
	f.want(0, "approve", "1")
	f.team([]answer{{Stderr: "first line\nError: Bob API key is required.\nlast line\n", Exit: 1, NoResult: true}})
	r := f.want(3, "run")
	oneLineWith(t, r.stderr, "halted", "BOB_API_KEY", "`factory run`")
	if j := f.job(1); j.Stage != job.Approved {
		t.Errorf("job = %+v", j)
	}
}

func TestPlanWhenBobIsUnavailable(t *testing.T) {
	f := newFixture(t)
	t.Setenv("BOB_API_KEY", testKey)
	f.want(0, "add", "retry downloads")
	f.script(answer{Stderr: "Error: Bob API key is required.\n", Exit: 1, NoResult: true})
	oneLineWith(t, f.want(1, "plan").stderr, "BOB_API_KEY", "`factory plan`")
	if j := f.job(1); j.Stage != job.Queued {
		t.Errorf("job = %+v", j)
	}
}

func TestCancelled(t *testing.T) {
	f := newFixture(t)
	t.Setenv("BOB_API_KEY", testKey)
	f.add("queued", job.Queued)
	f.add("approved", job.Approved)
	f.add("to approve", job.PlanReady)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, args := range [][]string{{"plan"}, {"run"}, {"approve", "3", "2"}, {"rework", "3"}, {"status"}} {
		r := runMain(ctx, args...)
		if r.code != 1 {
			t.Errorf("factory %q: %v", args, r)
		}
		oneLineWith(t, r.stderr, "stopped", "job stays where it is", "`factory "+args[0])
	}
	if f.job(1).Stage != job.Queued || f.job(2).Stage != job.Approved || f.job(3).Stage != job.PlanReady {
		t.Error("a job was changed")
	}
}

// writeDecisions writes records into a job's decision log, one line each.
func (f *fixture) writeDecisions(id int, records ...decide.Record) {
	f.t.Helper()
	for _, r := range records {
		r.Time = time.Now().UTC()
		if err := decide.Append(f.path(id, "decisions.jsonl"), r); err != nil {
			f.t.Fatal(err)
		}
	}
}

// The status table says where a working job is, with its pass and phase, and
// names the gates that must pass and are red.
func TestStatusShowsPassAndRedGates(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Working, func(j *job.Job) { j.Pass, j.Phase = 2, job.PhaseVerify })
	gates := "## Gates\n- `true`: green at base, must pass\n- `make lint`: green at base, must pass\n"
	planMD := strings.Replace(planText("retry downloads"), "## Gates\n- `true`: green at base, must pass\n", gates, 1)
	writeFile(t, f.path(1, "plan.md"), planMD)
	h, err := f.store().Acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.PlanHash = plan.Hash([]byte(planMD))
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	h.Release()
	writeFile(t, f.path(1, "passes/2/gates/checks.json"), `[{"command":"true","exitCode":0},{"command":"make lint","exitCode":2}]`)
	got := f.want(0, "status").stdout
	contains(t, got, "working (pass 2, verify)", "job 1: red after the last verify: `make lint`")
	if strings.Contains(got, "`true`") {
		t.Errorf("a green gate is named:\n%s", got)
	}
}

// show names the decision log and the manager's last decision.
func TestShowPrintsTheLastDecision(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Working, func(j *job.Job) { j.Pass, j.Phase = 2, job.PhaseWork })
	f.writeDecisions(1,
		decide.Record{Pass: 1, Kind: "next", Decision: json.RawMessage(`{"pieces":[{"instruction":"a"}]}`)},
		decide.Record{Pass: 1, Kind: "integrity", Decision: json.RawMessage(`{"findings":[]}`)},
		decide.Record{Pass: 2, Kind: "next", Decision: json.RawMessage(`{"pieces":[{"instruction":"a"},{"instruction":"b"}]}`)},
	)
	got := f.want(0, "show", "1").stdout
	contains(t, got, "decisions: "+f.path(1, "decisions.jsonl"), "last decision: next of pass 2: 2 pieces")
	if strings.Contains(got, "changed the plan") {
		t.Errorf("show says the manager changed the plan:\n%s", got)
	}
	// A job with no decision has no such lines.
	f.add("other", job.Approved)
	if got := f.want(0, "show", "2").stdout; strings.Contains(got, "decisions:") || strings.Contains(got, "last decision") {
		t.Errorf("a job without decisions:\n%s", got)
	}
}

// show tells what each worker of the current pass has used, with its piece's
// first line, cleaned.
func TestShowPrintsTheWorkers(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Working, func(j *job.Job) {
		j.Pass, j.PiecesPass, j.Phase, j.Cost = 2, 2, job.PhaseMerge, 13145
		j.Pieces = []job.Piece{
			{K: 1, Instruction: "fix the parser\nand keep its tests", State: "merged", Tokens: 12345},
			{K: 2, Instruction: "fix the\x1b[31m linter", State: "failed", Tokens: 800},
		}
	})
	got := f.want(0, "show", "1").stdout
	contains(t, got, "cost 13145 tokens\nworkers of pass 2:\n"+
		"- worker 1 (merged): 12345 tokens, fix the parser\n"+
		"- worker 2 (failed): 800 tokens, fix the[31m linter\n")
	if strings.Contains(got, "\x1b") || strings.Contains(got, "keep its tests") {
		t.Errorf("the text is not cleaned or cut at its first line:\n%s", got)
	}
	// A job without pieces has no such lines.
	f.add("other", job.Approved)
	if got := f.want(0, "show", "2").stdout; strings.Contains(got, "workers of pass") {
		t.Errorf("a job without pieces:\n%s", got)
	}
}

// A job in a new pass keeps the pieces of the pass before, until the manager
// has decided. show says whose they are, also for a job that is not working.
func TestShowSaysWhichPassTheWorkersAreOf(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.Working, func(j *job.Job) {
		j.Pass, j.PiecesPass, j.Phase = 2, 1, job.PhaseNext
		j.Pieces = []job.Piece{{K: 1, Instruction: "fix the parser", State: "merged", Tokens: 12345}}
	})
	contains(t, f.want(0, "show", "1").stdout, "workers of pass 1:\n- worker 1 (merged): 12345 tokens, fix the parser\n")
	f.add("stuck", job.Stuck, func(j *job.Job) {
		j.Pass, j.PiecesPass = 3, 2
		j.Pieces = []job.Piece{{K: 1, Instruction: "fix the linter", State: "failed", Tokens: 8}}
	})
	contains(t, f.want(0, "show", "2").stdout, "workers of pass 2:\n- worker 1 (failed): 8 tokens, fix the linter\n")
}

// A job is in plan-ready after the manager changed the plan: show and status
// say why, in the manager's words.
func TestShowAndStatusSayWhyTheManagerChangedThePlan(t *testing.T) {
	f := newFixture(t)
	f.add("retry downloads", job.PlanReady, func(j *job.Job) { j.Pass = 2 })
	f.writeDecisions(1, decide.Record{Pass: 2, Kind: "next",
		Decision: json.RawMessage(`{"replan":{"reason":"the lint gate cannot pass without a new tool","plan":"# x"}}`)})
	want := "the manager changed the plan: the lint gate cannot pass without a new tool"
	contains(t, f.want(0, "show", "1").stdout, "last decision: next of pass 2: replan: the lint gate cannot pass without a new tool", want)
	contains(t, f.want(0, "status").stdout, "job 1: "+want)
}
