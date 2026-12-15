// Package proc runs external commands. Each gets a timeout and its own
// process group, and nothing in that group outlives the command.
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrTimeout means the command ran longer than it was allowed to.
var ErrTimeout = errors.New("timed out")

// killDelay is how long a process group gets to react to SIGTERM, and how
// long Run then waits for anything that should follow at once.
var killDelay = 10 * time.Second

const pollInterval = 10 * time.Millisecond

// canaryTimeout bounds the reaper canary, which normally returns in
// milliseconds.
const canaryTimeout = 5 * time.Second

// KeyVariable is the environment variable with the key for Bob. Commands do
// not inherit it: only one whose Env has it gets it.
const KeyVariable = "BOB_API_KEY"

// sessionVariable is the marker a Bob session puts on everything it runs, and
// bob refuses to start under it, so it is stripped like the key: the factory
// must work when a Bob session runs it.
const sessionVariable = "BOB_SESSION"

// scrubEnv removes the variables a command must not inherit, whatever started
// it.
func scrubEnv(env []string) []string {
	return slices.DeleteFunc(env, func(v string) bool {
		return strings.HasPrefix(v, KeyVariable+"=") || strings.HasPrefix(v, sessionVariable+"=")
	})
}

// Cmd is a command to run.
type Cmd struct {
	Dir  string
	Args []string
	// Env is added to the inherited environment, which is without KeyVariable
	// and the session marker.
	Env   []string
	Stdin io.Reader
	// Stdout also receives standard output as it is produced.
	Stdout  io.Writer
	Timeout time.Duration
	// PIDFile records the process group while it runs, for KillStale.
	PIDFile string
}

// Result is what a command did. ExitCode is -1 when a signal ended it.
type Result struct {
	ExitCode       int
	Stdout, Stderr string
	Duration       time.Duration
}

// Run runs c to its end and kills whatever it leaves behind in its process
// group. A non-zero exit is not an error. A timeout is ErrTimeout and a
// cancelled ctx is context.Canceled; both come with the output so far.
func Run(ctx context.Context, c Cmd) (Result, error) {
	if len(c.Args) == 0 {
		return Result{}, errors.New("no command given")
	}
	if c.Timeout <= 0 {
		return Result{}, fmt.Errorf("%s: no timeout given", c.Args[0])
	}
	if ctx.Err() != nil {
		return Result{}, stopped(ctx)
	}

	cmd := exec.Command(c.Args[0], c.Args[1:]...)
	cmd.Dir = c.Dir
	cmd.Env = append(scrubEnv(cmd.Environ()), c.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// exec.Cmd's own copying would make Wait wait for every process that
	// still holds a pipe, so Run does the copying itself.
	stdout, stderr := &output{live: c.Stdout}, &output{}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = outRead.Close() }()
	defer func() { _ = outWrite.Close() }()
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = errRead.Close() }()
	defer func() { _ = errWrite.Close() }()
	cmd.Stdout, cmd.Stderr = outWrite, errWrite
	var copies sync.WaitGroup
	if c.Stdin != nil {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return Result{}, err
		}
		copies.Go(func() {
			// A command may exit without reading all its input.
			_, _ = io.Copy(stdin, c.Stdin)
			_ = stdin.Close()
		})
	}

	// Discover the reaper before the command starts, so the record is
	// written as soon as it does. The first discovery is bounded by
	// canaryTimeout and sits outside the command's timeout.
	reaper := 0
	if c.PIDFile != "" {
		reaper = reaperPID()
	}
	begin := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	g := group{PGID: cmd.Process.Pid, Reaper: reaper, StartedAfter: begin, StartedBefore: time.Now()}
	var stop error
	if c.PIDFile != "" {
		if stop = g.write(c.PIDFile); stop == nil {
			defer func() { _ = os.Remove(c.PIDFile) }()
		}
	}

	_ = outWrite.Close()
	_ = errWrite.Close()
	copies.Go(func() { _, _ = io.Copy(stdout, outRead) })
	copies.Go(func() { _, _ = io.Copy(stderr, errRead) })
	copied := make(chan struct{})
	go func() { copies.Wait(); close(copied) }()
	var waitErr error
	exited := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(exited) }()

	if stop == nil {
		stop = waitExit(ctx, exited, c.Timeout)
	}
	killErr := g.kill()
	reaped := closedSoon(exited)
	duration := time.Since(begin)
	// A process that left the group may still hold the output.
	if !closedSoon(copied) {
		_ = outRead.Close()
		_ = errRead.Close()
		closedSoon(copied)
	}

	res := Result{ExitCode: -1, Duration: duration}
	var liveErr error
	res.Stdout, liveErr = stdout.result()
	res.Stderr, _ = stderr.result()
	if liveErr != nil {
		liveErr = fmt.Errorf("writing live output: %w", liveErr)
	}
	if !reaped {
		return res, errors.Join(stop, killErr, errors.New("command cannot be killed"))
	}
	res.ExitCode = cmd.ProcessState.ExitCode()
	if exit := (*exec.ExitError)(nil); errors.As(waitErr, &exit) {
		waitErr = nil
	}
	return res, errors.Join(stop, waitErr, liveErr, killErr)
}

func waitExit(ctx context.Context, exited <-chan struct{}, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return stopped(ctx)
	case <-timer.C:
		if ctx.Err() != nil {
			return stopped(ctx)
		}
		return fmt.Errorf("%w after %s", ErrTimeout, timeout)
	}
}

func stopped(ctx context.Context) error {
	if err := ctx.Err(); errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return ctx.Err()
}

func closedSoon(c <-chan struct{}) bool {
	timer := time.NewTimer(killDelay)
	defer timer.Stop()
	select {
	case <-c:
		return true
	case <-timer.C:
		return false
	}
}

// output collects what a command writes. It keeps accepting output after
// live fails, so that the command does not block on a full pipe.
type output struct {
	live io.Writer

	mu      sync.Mutex
	buf     bytes.Buffer
	liveErr error
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.buf.Write(p)
	failed := o.liveErr != nil
	o.mu.Unlock()
	if o.live == nil || failed {
		return len(p), nil
	}
	// Not under the lock: live may block, and Run must still be able to end.
	if _, err := o.live.Write(p); err != nil {
		o.mu.Lock()
		o.liveErr = err
		o.mu.Unlock()
	}
	return len(p), nil
}

func (o *output) result() (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String(), o.liveErr
}

// group is a process group and when its leader started. The operating
// system stamps the start time, so Run only knows bounds for it; measuring
// those is immediate, unlike asking ps, and leaves no time in which the
// command runs unrecorded.
type group struct {
	PGID int `json:"pgid"`
	// Reaper is the process that orphans of this group are reparented to
	// when their parent dies: 1 on a normal system, the container's
	// subreaper otherwise. A record from an older factory has no field and
	// decodes to zero, which is treated as 1; a new record always carries
	// the discovered value.
	Reaper        int       `json:"reaper,omitempty"`
	StartedAfter  time.Time `json:"startedAfter"`
	StartedBefore time.Time `json:"startedBefore"`
}

// reaper is Reaper, with the zero value of an older record meaning init.
func (g group) reaper() int {
	if g.Reaper == 0 {
		return 1
	}
	return g.Reaper
}

// reaperPID returns the process that orphans of this factory's subtree are
// reparented to. It is discovered once, lazily; see findReaper. A sync.Once
// in a function, rather than sync.OnceValue, keeps the package's
// initialization from cycling through Run.
func reaperPID() int {
	reaperOnce.Do(func() { reaperValue = findReaper() })
	return reaperValue
}

var (
	reaperOnce  sync.Once
	reaperValue int
)

// findReaper discovers the process that orphans of this factory's subtree are
// reparented to, and returns 1 if it cannot. The canary is a shell that forks
// a sleep and exits. The orphaned sleep is reparented to the nearest subreaper
// of its ancestry, exactly as an orphan in a group Run starts is: both
// descend from this factory process, and reparenting goes to the nearest
// subreaper of the orphan's ancestry.
func findReaper() int {
	dir, err := os.MkdirTemp("", "factory-reaper")
	if err != nil {
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	child := filepath.Join(dir, "child")
	// POSIX: fork a background sleep, record its PID, and exit at once. No
	// job control or setsid is involved; the kernel does the reparenting.
	// This is not run through Run, whose group kill would end the canary
	// before its parent can be read.
	ctx, cancel := context.WithTimeout(context.Background(), canaryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 60 & echo $! >"$1"`, "sh", child)
	// The canary must not see the key or the session marker, like any other
	// command.
	cmd.Env = scrubEnv(os.Environ())
	if err := cmd.Start(); err != nil {
		return 1
	}
	if err := cmd.Wait(); err != nil || ctx.Err() != nil {
		// The shell did not finish in time; its sleep, if it started,
		// exits on its own within a minute.
		return 1
	}
	b, err := os.ReadFile(child)
	if err != nil {
		return 1
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 1
	}
	found := false
	reaper := 0
	if procs, err := processes(); err == nil {
		for _, p := range procs {
			if p.pid == pid {
				found = true
				reaper = p.ppid
				break
			}
		}
	}
	// Signal only a PID the snapshot verified. A failed or incomplete scan
	// must not become a kill of a reused or otherwise unverified PID; then
	// it is better to leave the canary sleep, which exits on its own, than
	// to signal a target that was never seen.
	if found {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if !found || reaper <= 0 {
		return 1
	}
	return reaper
}

func (g group) write(path string) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// kill ends the group: SIGTERM, then SIGKILL after killDelay.
func (g group) kill() error {
	sig := syscall.SIGTERM
	_ = syscall.Kill(-g.PGID, sig)
	for end := time.Now().Add(killDelay); g.alive(); time.Sleep(pollInterval) {
		if time.Now().After(end) {
			if sig == syscall.SIGKILL {
				return fmt.Errorf("process group %d survived SIGKILL", g.PGID)
			}
			sig = syscall.SIGKILL
			end = time.Now().Add(killDelay)
		}
		if sig == syscall.SIGKILL {
			// Repeated, to catch processes forked meanwhile.
			_ = syscall.Kill(-g.PGID, sig)
		}
	}
	return nil
}

// alive reports whether the group has a process that can be signalled.
// macOS answers EPERM for a group of zombies only.
func (g group) alive() bool { return syscall.Kill(-g.PGID, 0) == nil }

// KillStale kills the process group that a Run recorded in pidFile if it
// outlived the factory process that started it, and removes the file. A
// group that merely has the same ID is left alone. A missing file is fine.
func KillStale(pidFile string) error {
	b, err := os.ReadFile(pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var g group
	if err := json.Unmarshal(b, &g); err != nil || g.PGID <= 1 {
		return errors.Join(fmt.Errorf("%s: not a process group record", pidFile), os.Remove(pidFile))
	}
	if g.PGID != syscall.Getpgrp() {
		procs, err := processes()
		if err != nil {
			return err
		}
		if g.isOurs(procs) {
			if err := g.kill(); err != nil {
				return err
			}
		}
	}
	return os.Remove(pidFile)
}

type process struct {
	pid, ppid, pgid int
	started         time.Time
}

// isOurs reports whether procs holds live members of the recorded group.
func (g group) isOurs(procs []process) bool {
	var members []process
	inGroup := map[int]bool{}
	var booted time.Time
	for _, p := range procs {
		if p.pid == 1 {
			booted = p.started
		}
		if p.pgid == g.PGID {
			members = append(members, p)
			inGroup[p.pid] = true
		}
	}
	// ps shows whole seconds, and on Linux computes them.
	earliest := g.StartedAfter.Truncate(time.Second).Add(-time.Second)
	latest := g.StartedBefore.Add(time.Second)
	for _, p := range members {
		if p.pid == g.PGID {
			return !p.started.Before(earliest) && !p.started.After(latest)
		}
	}

	// The leader is dead. An ID is not reused while its group has members,
	// but this group may have ended and another may have had the ID since.
	// The members of ours started after it, in the same boot, and were
	// orphaned when the factory died; a shell's pipeline still has the shell.
	// An orphan's parent is init, or the container's reaper that took it in
	// init's place.
	//
	// This parent test is the ownership proof the record can express. If the
	// ID was recycled by a group whose own leader also died, its orphans
	// reparent to the same boot-time reaper and cannot be told from ours, so
	// they are killed. That is the accepted residual: macOS had the same
	// exposure through ppid == 1 before the reaper was recorded, and a
	// stronger proof would need cgroup-style ownership.
	reaper := g.reaper()
	if len(members) == 0 || booted.After(latest) {
		return false
	}
	for _, p := range members {
		if p.started.Before(earliest) || (p.ppid != 1 && p.ppid != reaper && !inGroup[p.ppid]) {
			return false
		}
	}
	return true
}

// processes lists all processes except zombies.
func processes() ([]process, error) {
	res, err := Run(context.Background(), Cmd{
		Args:    []string{"ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,lstart="},
		Env:     []string{"LC_ALL=C", "TZ=UTC"},
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("ps: exit status %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var procs []process
	for line := range strings.Lines(res.Stdout) {
		f := strings.Fields(line)
		if len(f) > 3 && strings.HasPrefix(f[3], "Z") {
			continue
		}
		if len(f) != 9 {
			return nil, fmt.Errorf("ps: unexpected line %q", line)
		}
		var p process
		var errs [4]error
		p.pid, errs[0] = strconv.Atoi(f[0])
		p.ppid, errs[1] = strconv.Atoi(f[1])
		p.pgid, errs[2] = strconv.Atoi(f[2])
		p.started, errs[3] = time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(f[4:], " "))
		if err := errors.Join(errs[:]...); err != nil {
			return nil, fmt.Errorf("ps: %w", err)
		}
		procs = append(procs, p)
	}
	return procs, nil
}
