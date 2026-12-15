package proc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const limit = 20 * time.Second

func shell(script string, args ...string) []string {
	return append([]string{"sh", "-c", script, "sh"}, args...)
}

// The test binary runs as a helper process when a test starts it that way.
// The helper places a process in its own session with exec.Cmd and
// SysProcAttr, rather than relying on a shell's job control or a setsid
// command, so the setup works wherever exec does.
const (
	helperVariable = "FACTORY_PROC_TEST_HELPER"
	helperChild    = "FACTORY_PROC_TEST_CHILD"
)

func TestMain(m *testing.M) {
	if os.Getenv(helperVariable) == "" {
		os.Exit(m.Run())
	}
	os.Exit(escapedOutput())
}

// escapedOutput starts a process in its own session, as a shell's job control
// gives a background job, and leaves it holding the inherited stdout and
// stderr before the helper exits.
func escapedOutput() int {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	record := []byte(strconv.Itoa(cmd.Process.Pid) + "\n")
	if err := os.WriteFile(os.Getenv(helperChild), record, 0o600); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// This process is the group leader Run kills; the escaped process lives on.
	_, _ = fmt.Fprintln(os.Stdout, "done")
	return 0
}

func shortKillDelay(t *testing.T, d time.Duration) {
	t.Helper()
	old := killDelay
	killDelay = d
	t.Cleanup(func() { killDelay = old })
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	for end := time.Now().Add(limit); ; time.Sleep(5 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		if bytes.HasSuffix(b, []byte("\n")) {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%s never held a process ID", path)
		}
	}
	if pid <= 1 {
		t.Fatalf("%s holds process ID %d", path, pid)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func running(pid int) bool { return syscall.Kill(pid, 0) == nil }

// wantGone allows time for init to reap an orphan that is already dead, which
// takes a while on a loaded machine.
func wantGone(t *testing.T, pid int) {
	t.Helper()
	for end := time.Now().Add(limit / 2); running(pid); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("process %d is still running", pid)
		}
	}
}

func TestRunCapturesOutput(t *testing.T) {
	dir := t.TempDir()
	var live bytes.Buffer
	res, err := Run(t.Context(), Cmd{
		Dir:     dir,
		Args:    shell(`cat; pwd -P; echo oops >&2; exit 3`),
		Stdin:   strings.NewReader("from stdin\n"),
		Stdout:  &live,
		Timeout: limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := "from stdin\n" + resolved + "\n"; res.Stdout != want || live.String() != want {
		t.Errorf("stdout %q, live %q, want %q", res.Stdout, live.String(), want)
	}
	if res.Stderr != "oops\n" || res.ExitCode != 3 || res.Duration <= 0 {
		t.Errorf("got %+v", res)
	}
}

func TestRunEnv(t *testing.T) {
	t.Setenv("FACTORY_TEST_INHERITED", "a")
	t.Setenv("FACTORY_TEST_REPLACED", "b")
	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"nil inherits":      {nil, "a b\n"},
		"empty inherits":    {[]string{}, "a b\n"},
		"others are append": {[]string{"FACTORY_TEST_REPLACED=c"}, "a c\n"},
	} {
		res, err := Run(t.Context(), Cmd{
			Args:    shell(`echo "$FACTORY_TEST_INHERITED $FACTORY_TEST_REPLACED"`),
			Env:     tc.env,
			Timeout: limit,
		})
		if err != nil || res.Stdout != tc.want {
			t.Errorf("%s: got %q, %v", name, res.Stdout, err)
		}
	}
}

func TestRunRefuses(t *testing.T) {
	for name, c := range map[string]Cmd{
		"no command":      {Timeout: limit},
		"no timeout":      {Args: []string{"true"}},
		"missing program": {Args: []string{"factory-test-no-such-program"}, Timeout: limit},
		"missing dir":     {Args: []string{"true"}, Dir: "/factory-test/no/such/dir", Timeout: limit},
	} {
		if _, err := Run(t.Context(), c); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// readyTimeout is a Timeout that fires only once a command has had time to
// start and report, even on a loaded machine. The commands that run under it
// report only when they are ready, so a failure to do so means the timeout
// fired too early. The timeout cannot be triggered by the test, so these tests
// take this long.
const readyTimeout = 3 * time.Second

func TestRunTimeoutKillsGroup(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	res, err := Run(t.Context(), Cmd{
		Dir: dir,
		// Reports only after both processes are recorded.
		Args: shell(`sleep 60 & echo $! >a
			sleep 60 & echo $! >b
			echo started
			wait`),
		Timeout: readyTimeout,
	})
	if !errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	if took := time.Since(start); took < readyTimeout || took > readyTimeout+killDelay/2 {
		t.Errorf("took %v although every process honours SIGTERM", took)
	}
	if res.Stdout != "started\n" {
		t.Errorf("output before the timeout was lost, or the command was not ready in time: %q", res.Stdout)
	}
	wantGone(t, readPID(t, filepath.Join(dir, "a")))
	wantGone(t, readPID(t, filepath.Join(dir, "b")))
}

func TestRunParentDeadlineIsTimeout(t *testing.T) {
	// Whether the deadline passes before or after the command starts, the
	// result is the same.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Run(ctx, Cmd{Args: []string{"sleep", "60"}, Timeout: limit}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
}

func TestRunKillsGroupThatIgnoresTerm(t *testing.T) {
	shortKillDelay(t, 200*time.Millisecond)
	dir := t.TempDir()
	_, err := Run(t.Context(), Cmd{
		Dir: dir,
		// The leader dies on SIGTERM; only its child ignores it, and says so
		// once it does.
		Args: shell(`sh -c 'trap "" TERM; echo $$ >stubborn; while :; do sleep 0.1; done' &
			wait`),
		Timeout: readyTimeout,
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	wantGone(t, readPID(t, filepath.Join(dir, "stubborn")))
}

func TestRunCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Cmd{Dir: dir, Args: shell(`sleep 60 & echo $! >child; wait`), Timeout: limit})
		done <- err
	}()
	pid := readPID(t, filepath.Join(dir, "child"))
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	wantGone(t, pid)

	// Starting this would fail with another error.
	_, err := Run(ctx, Cmd{Args: []string{"factory-test-no-such-program"}, Timeout: limit})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled: got %v, want context.Canceled", err)
	}
}

func TestRunKillsWhatTheCommandLeavesBehind(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	// The background sleep inherits stdin, stdout and stderr.
	res, err := Run(t.Context(), Cmd{
		Dir:     dir,
		Args:    shell(`sleep 60 <&0 & echo $! >child; echo done`),
		Stdin:   strings.NewReader(strings.Repeat("x", 1<<20)),
		Timeout: limit,
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "done\n" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if took := time.Since(start); took > killDelay/2 {
		t.Errorf("took %v", took)
	}
	wantGone(t, readPID(t, filepath.Join(dir, "child")))
}

// A process that moved to its own session is not killed with the group, but
// must not keep Run waiting for its output.
func TestRunReturnsWhenEscapedProcessHoldsOutput(t *testing.T) {
	shortKillDelay(t, 300*time.Millisecond)
	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	// The helper starts the process in its own session and exits while it
	// still holds the output.
	res, err := Run(t.Context(), Cmd{
		Dir:     dir,
		Args:    []string{exe},
		Env:     []string{helperVariable + "=1", helperChild + "=" + child},
		Timeout: limit,
	})
	if err != nil || res.Stdout != "done\n" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if took := time.Since(start); took > limit/2 {
		t.Errorf("took %v", took)
	}
	if !running(readPID(t, child)) {
		t.Error("the process did not escape, so this test proves nothing")
	}
}

func TestRunReturnsWhenStdinNeverEnds(t *testing.T) {
	shortKillDelay(t, 200*time.Millisecond)
	r, w := io.Pipe()
	defer func() { _ = w.Close() }()
	if _, err := Run(t.Context(), Cmd{Args: []string{"true"}, Stdin: r, Timeout: limit}); err != nil {
		t.Fatal(err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestRunReportsFailedLiveOutput(t *testing.T) {
	res, err := Run(t.Context(), Cmd{
		Args:    shell(`yes | head -n 100000`),
		Stdout:  failingWriter{},
		Timeout: limit,
	})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("got %v", err)
	}
	if res.ExitCode != 0 || len(res.Stdout) != 200000 {
		t.Errorf("exit %d with %d bytes captured", res.ExitCode, len(res.Stdout))
	}
}

func TestRunPIDFile(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "step.pid")
	res, err := Run(t.Context(), Cmd{
		Args:    shell(`while [ ! -s "$1" ]; do sleep 0.01; done; echo $$; cat "$1"`, pidFile),
		Timeout: limit,
		PIDFile: pidFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	pid, content, _ := strings.Cut(res.Stdout, "\n")
	var g group
	if err := json.Unmarshal([]byte(content), &g); err != nil {
		t.Fatalf("%q: %v", content, err)
	}
	if strconv.Itoa(g.PGID) != pid {
		t.Errorf("recorded group %d, process %s", g.PGID, pid)
	}
	if g.reaper() != reaperPID() {
		t.Errorf("recorded reaper %d, want %d", g.reaper(), reaperPID())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("left behind %v, %v", entries, err)
	}
}

func TestRunStopsWhenPIDFileCannotBeWritten(t *testing.T) {
	start := time.Now()
	_, err := Run(t.Context(), Cmd{
		Args:    []string{"sleep", "60"},
		Timeout: limit,
		PIDFile: filepath.Join(t.TempDir(), "missing", "step.pid"),
	})
	if !errors.Is(err, os.ErrNotExist) || time.Since(start) > limit/2 {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
}

// orphan starts script in its own process group the way Run does, and
// returns the record Run would have left had it been killed.
func orphan(t *testing.T, script string, args ...string) group {
	t.Helper()
	argv := shell(script, args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	g := group{Reaper: reaperPID(), StartedAfter: time.Now()}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	g.StartedBefore = time.Now()
	g.PGID = cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-g.PGID, syscall.SIGKILL)
		<-reaped
	})
	return g
}

// leaderless is an orphan whose leader has died, leaving the process pid.
func leaderless(t *testing.T) (g group, pid int) {
	t.Helper()
	child := filepath.Join(t.TempDir(), "child")
	g = orphan(t, `sleep 60 & echo $! >"$1"`, child)
	pid = readPID(t, child)
	wantGone(t, g.PGID)
	return g, pid
}

func record(t *testing.T, g group) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "step.pid")
	if err := g.write(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func killStale(t *testing.T, g group) {
	t.Helper()
	path := record(t, g)
	if err := KillStale(path); err != nil {
		t.Fatal(err)
	}
	wantRemoved(t, path)
}

func wantRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is still there: %v", path, err)
	}
}

func TestKillStale(t *testing.T) {
	t.Run("running group is killed", func(t *testing.T) {
		child := filepath.Join(t.TempDir(), "child")
		g := orphan(t, `sleep 60 & echo $! >"$1"; wait`, child)
		pid := readPID(t, child)
		killStale(t, g)
		wantGone(t, pid)
		wantGone(t, g.PGID)
	})

	t.Run("group that ignores SIGTERM is killed", func(t *testing.T) {
		shortKillDelay(t, 200*time.Millisecond)
		ready := filepath.Join(t.TempDir(), "ready")
		g := orphan(t, `trap '' TERM; echo $$ >"$1"; while :; do sleep 0.1; done`, ready)
		readPID(t, ready)
		killStale(t, g)
		wantGone(t, g.PGID)
	})

	t.Run("members of a dead leader are killed", func(t *testing.T) {
		g, pid := leaderless(t)
		killStale(t, g)
		wantGone(t, pid)
	})

	for name, shift := range map[string]time.Duration{"earlier": -time.Hour, "later": time.Hour} {
		t.Run("reused ID recorded "+name+" is left alone", func(t *testing.T) {
			g := orphan(t, `sleep 60 & wait`)
			g.StartedAfter = g.StartedAfter.Add(shift)
			g.StartedBefore = g.StartedBefore.Add(shift)
			killStale(t, g)
			if !running(g.PGID) {
				t.Error("killed a process it did not start")
			}
		})
	}

	// The ID now names another group, whose own leader has died too.
	t.Run("members started before the record are left alone", func(t *testing.T) {
		g, pid := leaderless(t)
		g.StartedAfter = g.StartedAfter.Add(time.Hour)
		g.StartedBefore = g.StartedBefore.Add(time.Hour)
		killStale(t, g)
		if !running(pid) {
			t.Error("killed a process it did not start")
		}
	})

	t.Run("members after a reboot are left alone", func(t *testing.T) {
		g, pid := leaderless(t)
		g.StartedAfter, g.StartedBefore = time.Unix(0, 0), time.Unix(1, 0)
		killStale(t, g)
		if !running(pid) {
			t.Error("killed a process it did not start")
		}
	})

	t.Run("members with a living parent elsewhere are left alone", func(t *testing.T) {
		leave := filepath.Join(t.TempDir(), "leave")
		g := orphan(t, `while [ ! -e "$1" ]; do sleep 0.01; done`, leave)
		// Joins the group as the second command of a shell pipeline does.
		other := exec.Command("sleep", "60")
		other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.PGID}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Process.Kill() }()
		if err := os.WriteFile(leave, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		wantGone(t, g.PGID)
		killStale(t, g)
		_ = other.Process.Kill()
		_ = other.Wait()
		if sig := other.ProcessState.Sys().(syscall.WaitStatus).Signal(); sig != syscall.SIGKILL {
			t.Errorf("a process whose parent is not part of the group got %v", sig)
		}
	})

	t.Run("finished group", func(t *testing.T) {
		g := orphan(t, `:`)
		wantGone(t, g.PGID)
		killStale(t, g)
	})

	t.Run("missing file", func(t *testing.T) {
		if err := KillStale(filepath.Join(t.TempDir(), "none.pid")); err != nil {
			t.Error(err)
		}
	})

	t.Run("unusable file", func(t *testing.T) {
		for _, content := range []string{"", "12", `{"pgid":0}`, `{"pgid":1}`, `{"pgid":-5}`, "not json"} {
			path := filepath.Join(t.TempDir(), "step.pid")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := KillStale(path); err == nil {
				t.Errorf("%q: no error", content)
			}
			wantRemoved(t, path)
		}
	})

	// Reaching the end of this test is the proof.
	t.Run("own group", func(t *testing.T) {
		killStale(t, group{PGID: syscall.Getpgrp(), StartedAfter: time.Unix(0, 0), StartedBefore: time.Now()})
	})
}

// A record written before the Reaper field existed has none, so its orphans
// went to init. A record with one accepts the process the environment
// actually reparents orphans to.
func TestGroupIsOursReaper(t *testing.T) {
	boot := time.Now().Add(-time.Hour)
	initProcess := process{pid: 1, ppid: 0, pgid: 1, started: boot}
	subreaper := process{pid: 896, ppid: 1, pgid: 1, started: boot}
	parent := process{pid: 300, ppid: 1, pgid: 1, started: boot.Add(time.Minute + time.Millisecond)}
	member := process{pid: 200, ppid: 1, pgid: 100, started: boot.Add(time.Minute + time.Millisecond)}

	t.Run("old record means init", func(t *testing.T) {
		// Exactly a record written before the field existed.
		var g group
		raw := fmt.Sprintf(`{"pgid":100,"startedAfter":%q,"startedBefore":%q}`,
			boot.Add(time.Minute).Format(time.RFC3339Nano),
			boot.Add(time.Minute+time.Second).Format(time.RFC3339Nano))
		if err := json.Unmarshal([]byte(raw), &g); err != nil {
			t.Fatal(err)
		}
		if g.Reaper != 0 || g.reaper() != 1 {
			t.Fatalf("old record has reaper %d/%d, want 0/1", g.Reaper, g.reaper())
		}
		if !g.isOurs([]process{initProcess, member}) {
			t.Error("an orphan reparented to init was not ours")
		}
		m := member
		m.ppid = parent.pid
		if g.isOurs([]process{initProcess, parent, m}) {
			t.Error("a member with a living parent elsewhere was ours")
		}
	})

	t.Run("record carries the reaper", func(t *testing.T) {
		g := group{
			PGID:          100,
			Reaper:        subreaper.pid,
			StartedAfter:  boot.Add(time.Minute),
			StartedBefore: boot.Add(time.Minute + time.Second),
		}
		m := member
		m.ppid = subreaper.pid
		if !g.isOurs([]process{initProcess, subreaper, m}) {
			t.Error("an orphan reparented to the recorded reaper was not ours")
		}
		m.ppid = parent.pid
		if g.isOurs([]process{initProcess, subreaper, parent, m}) {
			t.Error("a member with a living parent elsewhere was ours")
		}
	})

	t.Run("unrelated long-lived parent is left alone", func(t *testing.T) {
		// The parent started before the recorded window, which the rejected
		// pre-window-parent rule treated as a reaper. It is not init, not the
		// recorded reaper, and not in the group, so the member is left alone.
		g := group{
			PGID:          100,
			Reaper:        subreaper.pid,
			StartedAfter:  boot.Add(time.Minute),
			StartedBefore: boot.Add(time.Minute + time.Second),
		}
		unrelated := process{pid: 400, ppid: 1, pgid: 1, started: boot}
		m := member
		m.ppid = unrelated.pid
		if g.isOurs([]process{initProcess, subreaper, unrelated, m}) {
			t.Error("a member with an unrelated long-lived parent was ours")
		}
	})
}

// A Bob session marks everything it runs, and bob refuses to start under
// the marker, so no spawned command may see it — not even an empty value.
func TestRunStripsTheSessionMarker(t *testing.T) {
	for _, value := range []string{"1", ""} {
		t.Run("BOB_SESSION="+value, func(t *testing.T) {
			t.Setenv("BOB_SESSION", value)
			res, err := Run(t.Context(), Cmd{Args: shell(`printf %s "${BOB_SESSION-unset}"`), Timeout: limit})
			if err != nil {
				t.Fatal(err)
			}
			if res.Stdout != "unset" {
				t.Errorf("the command sees %q", res.Stdout)
			}
		})
	}
}

// Only Bob may see the key. Checks, hooks, git and gh get the rest.
func TestRunKeepsTheKey(t *testing.T) {
	t.Setenv("BOB_API_KEY", "from the environment")
	t.Setenv("BOB_API_KEY_NOT", "passed on")
	const script = `printf %s "${BOB_API_KEY-unset} $BOB_API_KEY_NOT"`
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{nil, "unset passed on"},
		{[]string{"BOB_API_KEY=given"}, "given passed on"},
	} {
		res, err := Run(t.Context(), Cmd{Args: shell(script), Env: tc.env, Timeout: limit})
		if err != nil {
			t.Fatal(err)
		}
		if res.Stdout != tc.want {
			t.Errorf("Env %v: the command sees %q, want %q", tc.env, res.Stdout, tc.want)
		}
	}
}
