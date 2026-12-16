package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const limit = 20 * time.Second

// run runs commands in a fresh directory and returns where its output went.
func run(t *testing.T, ctx context.Context, commands []string, timeout time.Duration) ([]Outcome, string, error) {
	t.Helper()
	outDir := filepath.Join(t.TempDir(), "out")
	outcomes, err := Run(ctx, t.TempDir(), commands, outDir, filepath.Join(t.TempDir(), "pid"), timeout)
	return outcomes, outDir, err
}

func mustRun(t *testing.T, commands []string) ([]Outcome, string) {
	t.Helper()
	outcomes, outDir, err := run(t, context.Background(), commands, limit)
	if err != nil {
		t.Fatal(err)
	}
	return outcomes, outDir
}

func exitCodes(outcomes []Outcome) []int {
	var codes []int
	for _, o := range outcomes {
		codes = append(codes, o.ExitCode)
	}
	return codes
}

func TestRunsAllDespiteFailure(t *testing.T) {
	outcomes, _ := mustRun(t, []string{"true", "false", "true"})
	if got := fmt.Sprint(exitCodes(outcomes)); got != "[0 1 0]" {
		t.Fatalf("exit codes = %s, want [0 1 0]", got)
	}
	for i, want := range []bool{true, false, true} {
		if outcomes[i].Passed() != want {
			t.Errorf("check %d (%s): Passed = %v, want %v", i+1, outcomes[i].Command, outcomes[i].Passed(), want)
		}
	}
}

func TestOutputSaved(t *testing.T) {
	outcomes, outDir := mustRun(t, []string{
		"echo out1; echo err1 >&2",
		"echo out2",
	})
	for i, want := range []string{"out1\nerr1\n", "out2\n"} {
		path := filepath.Join(outDir, strconv.Itoa(i+1)+".log")
		if outcomes[i].OutputPath != path {
			t.Errorf("OutputPath = %q, want %q", outcomes[i].OutputPath, path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != want {
			t.Errorf("%s = %q, want %q", path, b, want)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want 0600", path, fi.Mode().Perm())
		}
	}
	b, err := os.ReadFile(filepath.Join(outDir, "checks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved []Outcome
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(saved) != fmt.Sprint(outcomes) || len(saved) != 2 {
		t.Errorf("checks.json = %+v, want %+v", saved, outcomes)
	}
	for _, p := range []string{outDir, filepath.Join(outDir, "checks.json")} {
		fi, _ := os.Stat(p)
		want := os.FileMode(0o600)
		if fi.IsDir() {
			want = 0o700
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", p, fi.Mode().Perm(), want)
		}
	}
}

func TestStderrAndStdoutKeepTheirOrder(t *testing.T) {
	_, outDir := mustRun(t, []string{"echo a; echo b >&2; echo c; echo d >&2"})
	b, _ := os.ReadFile(filepath.Join(outDir, "1.log"))
	if string(b) != "a\nb\nc\nd\n" {
		t.Errorf("log = %q, want the lines in the order they were written", b)
	}
}

func TestChecksJSONIsWrittenAfterEveryCheck(t *testing.T) {
	// The second check looks at what the first left behind.
	outDir := filepath.Join(t.TempDir(), "out")
	probe := fmt.Sprintf("grep -q '\"command\": *\"true\"' %s/checks.json", outDir)
	outcomes, err := Run(context.Background(), t.TempDir(), []string{"true", probe}, outDir, "", limit)
	if err != nil {
		t.Fatal(err)
	}
	if !outcomes[1].Passed() {
		t.Fatalf("checks.json did not hold the first outcome while the second check ran (exit %d)", outcomes[1].ExitCode)
	}
}

func TestRunsInDirWithTheEnvironment(t *testing.T) {
	t.Setenv("FACTORY_CHECK_TEST_VAR", "kept")
	dir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "out")
	if _, err := Run(context.Background(), dir, []string{`pwd -P; echo "$FACTORY_CHECK_TEST_VAR"`}, outDir, "", limit); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	b, _ := os.ReadFile(filepath.Join(outDir, "1.log"))
	if want := real + "\nkept\n"; string(b) != want {
		t.Errorf("log = %q, want %q", b, want)
	}
}

func TestStaleFilesAreRemoved(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "out")
	os.MkdirAll(outDir, 0o700)
	for name, body := range map[string]string{
		"1.log": "old one", "2.log": "old two", "7.log": "old seven",
		"checks.json": `[{"command":"old"}]`, "checks.json.tmp": "old", "notes.txt": "mine",
	} {
		os.WriteFile(filepath.Join(outDir, name), []byte(body), 0o600)
	}
	if _, err := Run(context.Background(), t.TempDir(), []string{"echo new"}, outDir, "", limit); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"2.log", "7.log", "checks.json.tmp"} {
		if _, err := os.Stat(filepath.Join(outDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived from the earlier run", name)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, "1.log")); string(b) != "new\n" {
		t.Errorf("1.log = %q, want only this run's output", b)
	}
	var saved []Outcome
	b, _ := os.ReadFile(filepath.Join(outDir, "checks.json"))
	if err := json.Unmarshal(b, &saved); err != nil || len(saved) != 1 || saved[0].Command != "echo new" {
		t.Errorf("checks.json = %s (%v), want this run's outcome", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, "notes.txt")); string(b) != "mine" {
		t.Errorf("an unrelated file was touched: %q", b)
	}
}

func TestTimeoutIsFailure(t *testing.T) {
	outcomes, _, err := run(t, context.Background(), []string{"echo started; sleep 30", "echo after"}, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 2 {
		t.Fatalf("got %d outcomes, want 2: later checks must still run", len(outcomes))
	}
	if !outcomes[0].TimedOut || outcomes[0].Passed() {
		t.Errorf("first outcome = %+v, want a timeout that is not a pass", outcomes[0])
	}
	if outcomes[0].Duration > 10*time.Second {
		t.Errorf("duration = %s, the command was not stopped at its timeout", outcomes[0].Duration)
	}
	if b, _ := os.ReadFile(outcomes[0].OutputPath); string(b) != "started\n" {
		t.Errorf("output before the timeout = %q, want it kept", b)
	}
	if outcomes[1].TimedOut || !outcomes[1].Passed() {
		t.Errorf("second outcome = %+v, want a pass", outcomes[1])
	}
}

func TestCancelIsError(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if b, _ := os.ReadFile(pidFile); strings.HasSuffix(string(b), "\n") {
				break
			}
		}
		cancel()
	}()
	outcomes, outDir, err := run(t, ctx, []string{"true", "echo $$ > " + pidFile + "; sleep 30", "echo never"}, limit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(outcomes) != 1 || outcomes[0].Command != "true" || !outcomes[0].Passed() {
		t.Errorf("outcomes = %+v, want only the check that finished", outcomes)
	}
	if _, err := os.Stat(filepath.Join(outDir, "3.log")); err == nil {
		t.Error("a check ran after the cancel")
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for end := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d outlived the cancelled run", pid)
		}
	}
	var saved []Outcome
	data, _ := os.ReadFile(filepath.Join(outDir, "checks.json"))
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 1 {
		t.Errorf("checks.json = %s (%v), want the one finished outcome", data, err)
	}
}

func TestAlreadyCancelledRunsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcomes, outDir, err := run(t, ctx, []string{"true"}, limit)
	if !errors.Is(err, context.Canceled) || len(outcomes) != 0 {
		t.Fatalf("outcomes, err = %+v, %v; want none and context.Canceled", outcomes, err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "1.log")); err == nil {
		t.Error("a check ran")
	}
}

func TestExpiredDeadlineIsNotATimeoutOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	outcomes, _, err := run(t, ctx, []string{"sleep 30", "true"}, limit)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if len(outcomes) != 0 {
		t.Errorf("outcomes = %+v, want none: the run was cut short, not the check", outcomes)
	}
}

func TestEmptyListRefused(t *testing.T) {
	for _, commands := range [][]string{nil, {}} {
		outcomes, outDir, err := run(t, context.Background(), commands, limit)
		if err == nil || len(outcomes) != 0 {
			t.Errorf("Run(%v) = %+v, %v; want an error: nothing checked is not a pass", commands, outcomes, err)
		}
		if _, err := os.Stat(filepath.Join(outDir, "checks.json")); err == nil {
			t.Error("checks.json written for an empty list")
		}
	}
}

func TestBlankCommandRefused(t *testing.T) {
	// sh -c "" exits 0, which would pass without checking anything.
	for _, bad := range []string{"", "  \n\t"} {
		outcomes, _, err := run(t, context.Background(), []string{"true", bad}, limit)
		if err == nil || len(outcomes) != 0 {
			t.Errorf("Run(true, %q) = %+v, %v; want an error before anything ran", bad, outcomes, err)
		}
	}
}

func TestNoTimeoutRefused(t *testing.T) {
	if _, _, err := run(t, context.Background(), []string{"true"}, 0); err == nil {
		t.Error("no error for a zero timeout")
	}
}

func TestMissingCommandFails(t *testing.T) {
	outcomes, _ := mustRun(t, []string{"factory-no-such-command-xyz"})
	o := outcomes[0]
	if o.ExitCode != 127 || o.Passed() || o.TimedOut {
		t.Fatalf("outcome = %+v, want exit 127 and a failure", o)
	}
	if b, _ := os.ReadFile(o.OutputPath); !strings.Contains(string(b), "factory-no-such-command-xyz") {
		t.Errorf("log = %q, want the shell's complaint", b)
	}
}

func TestMissingDirIsAnError(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "out")
	outcomes, err := Run(context.Background(), filepath.Join(t.TempDir(), "gone"), []string{"true"}, outDir, "", limit)
	if err == nil || len(outcomes) != 0 {
		t.Fatalf("Run = %+v, %v; want an error: a check that cannot start is not a pass", outcomes, err)
	}
}

func TestKilledBySignalIsNotAPass(t *testing.T) {
	outcomes, _ := mustRun(t, []string{"kill -KILL $$"})
	if o := outcomes[0]; o.Passed() || o.ExitCode == 0 {
		t.Errorf("outcome = %+v, want a failure", o)
	}
}

func TestUnwritableOutDirIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	outDir := filepath.Join(t.TempDir(), "out")
	os.MkdirAll(outDir, 0o500)
	t.Cleanup(func() { os.Chmod(outDir, 0o700) })
	ran := filepath.Join(t.TempDir(), "ran")
	outcomes, err := Run(context.Background(), t.TempDir(), []string{"touch " + ran}, outDir, "", limit)
	if err == nil || len(outcomes) != 0 {
		t.Fatalf("Run = %+v, %v; want an error", outcomes, err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the check ran although its output could not be kept")
	}
}

func TestPassed(t *testing.T) {
	for _, tc := range []struct {
		o    Outcome
		want bool
	}{
		{Outcome{ExitCode: 0}, true},
		{Outcome{ExitCode: 1}, false},
		{Outcome{ExitCode: -1}, false},
		{Outcome{ExitCode: 0, TimedOut: true}, false},
	} {
		if got := tc.o.Passed(); got != tc.want {
			t.Errorf("%+v.Passed() = %v, want %v", tc.o, got, tc.want)
		}
	}
}

// failing writes a log and returns a failed outcome for it.
func failing(t *testing.T, command, log string) Outcome {
	t.Helper()
	path := filepath.Join(t.TempDir(), "1.log")
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	return Outcome{Command: command, ExitCode: 1, Duration: 1500 * time.Millisecond, OutputPath: path}
}

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestReportTail(t *testing.T) {
	bad := failing(t, "go test ./...", numbered(500))
	good := Outcome{Command: "go build ./...", Duration: 2 * time.Second, OutputPath: filepath.Join(t.TempDir(), "none.log")}
	slow := Outcome{Command: "golangci-lint run", ExitCode: -1, TimedOut: true, Duration: time.Minute, OutputPath: failing(t, "", "lint output\n").OutputPath}
	r := Report([]Outcome{good, bad, slow})

	for _, want := range []string{
		"PASS `go build ./...`", "exit 0", "2s",
		"FAIL `go test ./...`", "exit 1", "1.5s",
		"FAIL `golangci-lint run`", "timed out", "1m0s",
		"line 500\n", "line 301\n", "lint output\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("report lacks %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "line 300\n") {
		t.Errorf("report holds more than the last 200 lines:\n%s", r)
	}
	if strings.Contains(r, "none.log") {
		t.Errorf("report shows a passing check's log:\n%s", r)
	}
	if strings.Index(r, "PASS") > strings.Index(r, "FAIL") {
		t.Errorf("summary lines out of order:\n%s", r)
	}
}

func TestReportShortLogIsWhole(t *testing.T) {
	r := Report([]Outcome{failing(t, "x", "only line")})
	if !strings.Contains(r, "\nonly line\n") {
		t.Errorf("report = %s", r)
	}
}

func TestReportFenceOutgrowsBackticks(t *testing.T) {
	log := "before\n````\nnot the end ``````` still inside\nafter\n"
	r := Report([]Outcome{failing(t, "x", log)})
	fence := regexp.MustCompile("(?m)^`{3,}$")
	fences := fence.FindAllString(r, -1)
	// The content line "````" is itself a bare run, so look at the outer pair.
	if len(fences) < 2 {
		t.Fatalf("no fence found:\n%s", r)
	}
	open, closing := fences[0], fences[len(fences)-1]
	if open != closing || len(open) != 8 {
		t.Errorf("fence = %q ... %q, want two runs of 8 backticks (one more than the longest inside)\n%s", open, closing, r)
	}
	if !strings.Contains(r, "after\n"+closing+"\n") {
		t.Errorf("the closing fence does not follow the log:\n%s", r)
	}
}

func TestReportMakesOutputPrintable(t *testing.T) {
	log := "bad \xff\xfe bytes\nnul \x00 here\nescape \x1b[31mred\x1b[0m\r\nlast\n"
	r := Report([]Outcome{failing(t, "x", log)})
	for _, bad := range []string{"\x00", "\xff", "\x1b", "\r"} {
		if strings.Contains(r, bad) {
			t.Errorf("report still holds %q", bad)
		}
	}
	if !strings.Contains(r, "bad \uFFFD bytes") || !strings.Contains(r, "nul \uFFFD here") || !strings.Contains(r, "last\n") {
		t.Errorf("report lost the readable parts:\n%s", r)
	}
}

func TestReportHugeLogReadsOnlyTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "1.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	const size = 1 << 30
	if err := f.Truncate(size); err != nil {
		t.Skipf("cannot make a sparse file: %v", err)
	}
	tail := []byte("one\ntwo\nthe very end\n")
	if _, err := f.WriteAt(tail, size-int64(len(tail))); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := Report([]Outcome{{Command: "x", ExitCode: 1, OutputPath: path}})
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("Report allocated %d MiB for a 1 GiB log", used>>20)
	}
	if !strings.Contains(r, "one\ntwo\nthe very end\n") {
		t.Errorf("report lacks the end of the log")
	}
	if len(r) > 1<<20 {
		t.Errorf("report is %d bytes", len(r))
	}
}

func TestReportSingleHugeLineIsBounded(t *testing.T) {
	r := Report([]Outcome{failing(t, "x", strings.Repeat("y", 5<<20)+"\n")})
	if len(r) > 1<<20 {
		t.Errorf("report is %d bytes for one long line", len(r))
	}
}

func TestReportMissingLogIsSaid(t *testing.T) {
	r := Report([]Outcome{{Command: "x", ExitCode: 2, OutputPath: filepath.Join(t.TempDir(), "gone.log")}})
	if !strings.Contains(r, "FAIL `x`") || !strings.Contains(r, "cannot be read") {
		t.Errorf("report = %s", r)
	}
}

func TestReportEmptyLogIsSaid(t *testing.T) {
	r := Report([]Outcome{failing(t, "x", "")})
	if !strings.Contains(r, "no output") {
		t.Errorf("report = %s", r)
	}
}

func TestReportCommandWithBackticksAndNewlines(t *testing.T) {
	r := Report([]Outcome{failing(t, "echo `date`\nfalse", "x\n")})
	first := strings.SplitN(r, "\n", 4)
	if !strings.Contains(r, "FAIL ``echo `date` false``") {
		t.Errorf("command not shown safely on one line: %q", first)
	}
}

func TestReportNothingRanIsNotAPass(t *testing.T) {
	r := Report(nil)
	if strings.Contains(r, "PASS") || !strings.Contains(strings.ToLower(r), "no gates") {
		t.Errorf("report = %q", r)
	}
}

// A gate that is set aside is listed, marked, and its output left out.
func TestReportAside(t *testing.T) {
	r := ReportAside([]Outcome{failing(t, "make lint", "lint output\n"), failing(t, "make test", "test output\n")}, map[string]bool{"make lint": true})
	for _, want := range []string{"FAIL `make lint` (exit 1, 1.5s), not this task\n", "FAIL `make test` (exit 1, 1.5s)\n", "### Failed: `make test`", "test output"} {
		if !strings.Contains(r, want) {
			t.Errorf("report lacks %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "lint output") || strings.Contains(r, "Failed: `make lint`") {
		t.Errorf("report shows the output of a gate set aside:\n%s", r)
	}
}
