package job

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	helperEnv = "JOB_STORE_HELPER_ROOT"
	helperID  = "JOB_STORE_HELPER_ID"
)

// TestMain doubles as the child process of TestLockReleasedWhenProcessDies.
func TestMain(m *testing.M) {
	if root := os.Getenv(helperEnv); root != "" {
		os.Exit(holdLockUntilKilled(root, os.Getenv(helperID)))
	}
	os.Exit(m.Run())
}

func holdLockUntilKilled(root, id string) int {
	s, err := Open(root, "repo")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var n int
	fmt.Sscan(id, &n)
	h, err := s.Acquire(n)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("locked")
	// Blocking on stdin is not a runtime deadlock; the parent keeps the pipe open until it kills us.
	io.Copy(io.Discard, os.Stdin)
	runtime.KeepAlive(h)
	return 0
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustAdd(t *testing.T, s *Store, feature string) Job {
	t.Helper()
	j, err := s.Add(feature)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestAddAssignsIDs(t *testing.T) {
	s := newStore(t)
	for want := 1; want <= 3; want++ {
		j := mustAdd(t, s, "Add Login Page")
		if j.ID != want {
			t.Fatalf("ID = %d, want %d", j.ID, want)
		}
		if wantBranch := fmt.Sprintf("factory/%d-add-login-page", want); j.Branch != wantBranch {
			t.Errorf("Branch = %q, want %q", j.Branch, wantBranch)
		}
		if j.Stage != Queued {
			t.Errorf("Stage = %q, want %q", j.Stage, Queued)
		}
		if j.Created.IsZero() {
			t.Error("Created is zero")
		}
	}
}

func TestAddConcurrentNoDuplicates(t *testing.T) {
	root := t.TempDir()
	const n = 20
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = map[int]bool{}
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each goroutine opens its own Store, as separate processes would.
			s, err := Open(root, "repo")
			if err != nil {
				t.Error(err)
				return
			}
			j, err := s.Add("feature")
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if seen[j.ID] {
				t.Errorf("duplicate ID %d", j.ID)
			}
			seen[j.ID] = true
		}()
	}
	wg.Wait()
	for id := 1; id <= n; id++ {
		if !seen[id] {
			t.Errorf("ID %d never assigned", id)
		}
	}
	s, _ := Open(root, "repo")
	jobs, err := s.List()
	if err != nil || len(jobs) != n {
		t.Fatalf("List = %d jobs, err %v; want %d", len(jobs), err, n)
	}
}

func TestAddStoresFeatureUnchangedAndPrivate(t *testing.T) {
	s := newStore(t)
	feature := "  First line  \n\n\tsecond \"line\"; rm -rf /\n"
	j := mustAdd(t, s, feature)
	got, err := s.Get(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Feature != feature {
		t.Errorf("Feature = %q, want %q", got.Feature, feature)
	}
	if info, err := os.Stat(s.Dir(j.ID)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("job dir: %v, err %v; want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Join(s.Dir(j.ID), "job.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("job.json: %v, err %v; want 0600", info.Mode().Perm(), err)
	}
}

// The job that must be merged first is written with the job, in one write.
func TestAddAfter(t *testing.T) {
	s := newStore(t)
	first := mustAdd(t, s, "first")
	j, err := s.AddAfter("second", first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j.ID != 2 || j.After != first.ID || j.Stage != Queued {
		t.Errorf("job = %+v", j)
	}
	if got, err := s.Get(j.ID); err != nil || got.After != first.ID {
		t.Errorf("saved = %+v, %v", got, err)
	}
	if got, err := s.Get(first.ID); err != nil || got.After != 0 {
		t.Errorf("first = %+v, %v", got, err)
	}
}

func TestDir(t *testing.T) {
	s := newStore(t)
	if filepath.Base(s.Dir(7)) != "7" {
		t.Errorf("Dir(7) = %q", s.Dir(7))
	}
}

func TestPassDir(t *testing.T) {
	s := newStore(t)
	if got, want := s.PassDir(7, 3), filepath.Join(s.Dir(7), "passes", "3"); got != want {
		t.Errorf("PassDir = %q, want %q", got, want)
	}
}

func TestJobPassStateRoundTrips(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage = Working
	h.Job.Phase = PhaseMerge
	h.Job.Pass = 2
	h.Job.TaskHead = "abc123"
	h.Job.Pieces = []Piece{
		{K: 1, Instruction: "add the parser", Area: "internal/parse", State: "merged", Head: "def456"},
		{K: 2, Instruction: "wire it up", Area: "cmd", State: "conflict", Why: "both change main.go"},
		{K: 3, Instruction: "docs", State: "pending"},
	}
	h.Job.Progress = []OpenWork{
		{Red: []string{"task test", "task lint"}, Hashes: map[string]string{"task test": "h1", "task lint": "h2"}, Failures: map[string]int{"task test": 2}, Findings: 3},
		{Red: []string{"task test"}, Hashes: map[string]string{"task test": "h3"}, Failures: map[string]int{"task test": 3}},
	}
	want := h.Job
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	h.Release()

	got, err := s.Get(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reloaded job =\n%+v\nwant\n%+v", got, want)
	}
}

func TestListOrderedAndSkipsCrashedAdd(t *testing.T) {
	s := newStore(t)
	mustAdd(t, s, "one")
	// A crash between mkdir and the first write leaves an empty directory.
	if err := os.Mkdir(s.Dir(2), 0o700); err != nil {
		t.Fatal(err)
	}
	mustAdd(t, s, "three")
	jobs, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	if fmt.Sprint(ids) != "[1 3]" {
		t.Errorf("IDs = %v, want [1 3] (the crashed id 2 is never reused)", ids)
	}
	if _, err := s.Get(2); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get(2) = %v, want ErrNotFound", err)
	}
}

func TestListReportsCorruptJSON(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "one")
	path := filepath.Join(s.Dir(j.ID), "job.json")
	if err := os.WriteFile(path, []byte(`{"ID": 1, "Sta`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.List()
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("List error = %v, want one naming %s", err, path)
	}
}

func TestOldJobWithBudgetReads(t *testing.T) {
	j, err := decodeJob([]byte(`{"ID":1,"Stage":"approved","Cost":120,"CostBudget":2000000}`))
	if err != nil || j.Cost != 120 {
		t.Fatalf("decodeJob = %+v, %v; want cost 120", j, err)
	}
	dir := t.TempDir()
	if err := writeJob(dir, j); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, jobFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "CostBudget") {
		t.Errorf("job.json still has CostBudget:\n%s", data)
	}
	back, err := readJob(dir)
	if err != nil || back.Cost != 120 {
		t.Errorf("readJob = %+v, %v; want cost 120", back, err)
	}
}

func TestGetNotFound(t *testing.T) {
	s := newStore(t)
	if _, err := s.Get(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get = %v, want ErrNotFound", err)
	}
	if _, err := s.Acquire(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("Acquire = %v, want ErrNotFound", err)
	}
}

func TestAcquireTwice(t *testing.T) {
	s := newStore(t)
	a := mustAdd(t, s, "a")
	b := mustAdd(t, s, "b")

	h, err := s.Acquire(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(a.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Acquire = %v, want ErrBusy", err)
	}
	hb, err := s.Acquire(b.ID)
	if err != nil {
		t.Fatalf("other job should be acquirable: %v", err)
	}
	hb.Release()

	h.Release()
	h2, err := s.Acquire(a.ID)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	h2.Release()
}

func TestAcquireFromSecondStoreIsBusy(t *testing.T) {
	root := t.TempDir()
	s1, _ := Open(root, "repo")
	s2, _ := Open(root, "repo")
	j := mustAdd(t, s1, "a")
	h, err := s1.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if _, err := s2.Acquire(j.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("Acquire from second Store = %v, want ErrBusy", err)
	}
}

func TestSavePersistsAndAcquireRereads(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage = Stuck
	h.Job.Next = Stage(PhaseVerify)
	h.Job.Cost = 1500
	h.Job.Notes = append(h.Job.Notes, "hello")
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	h.Release()

	h2, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Release()
	if h2.Job.Stage != Stuck || h2.Job.Next != Stage(PhaseVerify) || h2.Job.Cost != 1500 || len(h2.Job.Notes) != 1 {
		t.Errorf("reloaded job = %+v", h2.Job)
	}
	got, err := s.Get(j.ID)
	if err != nil || got.Stage != Stuck {
		t.Errorf("Get = %+v, %v", got, err)
	}
}

func TestReleaseTwiceAndSaveAfterRelease(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	h.Release()
	if err := h.Save(); err == nil {
		t.Error("Save after Release succeeded, want error")
	}
	// The double Release must not have broken a lock someone else now holds.
	h2, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if _, err := s.Acquire(j.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("stale Release dropped another handle's lock: %v", err)
	}
	h2.Release()
}

func TestLockReleasedWhenProcessDies(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root, "repo")
	if err != nil {
		t.Fatal(err)
	}
	j := mustAdd(t, s, "a")

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+root, fmt.Sprintf("%s=%d", helperID, j.ID))
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe() // held open so the child blocks until killed
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("child said %q, err %v", line, err)
	}
	if _, err := s.Acquire(j.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("Acquire while child holds the lock = %v, want ErrBusy", err)
	}
	cmd.Process.Kill()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("child Wait = %v, want it killed", err)
	} else if ws, ok := exitErr.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child status = %v, want SIGKILL", exitErr)
	}
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatalf("Acquire after child died: %v", err)
	}
	h.Release()
}

// A child between fork and exec holds a copy of every descriptor, close-on-exec
// or not, so merely closing a lock file can leave the lock held for a moment.
// Release must unlock explicitly.
func TestReleaseIsNotDelayedByConcurrentFork(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					exec.Command("true").Run()
				}
			}
		}()
	}
	defer func() { close(stop); wg.Wait() }()

	for i := 0; i < 5000; i++ {
		h, err := s.Acquire(j.ID)
		if err != nil {
			t.Fatalf("Acquire %d after Release: %v", i, err)
		}
		h.Release()
		release, err := s.LockRun()
		if err != nil {
			t.Fatalf("LockRun %d after release: %v", i, err)
		}
		release()
	}
}

func TestAddRejectsInvalidUTF8(t *testing.T) {
	s := newStore(t)
	if _, err := s.Add("caf\xe9"); err == nil {
		t.Fatal("Add accepted invalid UTF-8, which JSON would silently rewrite")
	}
	if jobs, err := s.List(); err != nil || len(jobs) != 0 {
		t.Fatalf("rejected Add left jobs behind: %v, %v", jobs, err)
	}
	if j := mustAdd(t, s, "café"); j.ID != 1 {
		t.Errorf("ID after rejected Add = %d, want 1 (no ID is spent)", j.ID)
	}
}

func TestLockNotInheritedByChildProcess(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	release, err := s.LockRun()
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	release()
	// The child is still running; if it inherited either descriptor the lock would persist.
	h, err = s.Acquire(j.ID)
	if err != nil {
		t.Fatalf("child process holds the job lock: %v", err)
	}
	h.Release()
	release, err = s.LockRun()
	if err != nil {
		t.Fatalf("child process holds the run lock: %v", err)
	}
	release()
}

func TestLockRun(t *testing.T) {
	root := t.TempDir()
	s1, _ := Open(root, "repo")
	s2, _ := Open(root, "repo")
	release, err := s1.LockRun()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.LockRun(); !errors.Is(err, ErrRunLocked) {
		t.Fatalf("second LockRun = %v, want ErrRunLocked", err)
	}
	// Per-job locks are independent of the run lock.
	j := mustAdd(t, s2, "a")
	h, err := s2.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	release()
	release()
	release2, err := s2.LockRun()
	if err != nil {
		t.Fatalf("LockRun after release: %v", err)
	}
	release2()
}

// LockContext waits for whoever holds a lock of the same name, beside the job
// directories, and leaves the jobs, the run and other names alone.
func TestLock(t *testing.T) {
	root := t.TempDir()
	s1, _ := Open(root, "repo")
	s2, _ := Open(root, "repo")
	release, err := s1.LockContext(t.Context(), "base-gates-0123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "repo", "base-gates-0123.lock")); err != nil {
		t.Error("no lock file beside the job directories")
	}
	other, err := s2.LockContext(t.Context(), "base-gates-4567")
	if err != nil {
		t.Fatal(err)
	}
	other()
	run, err := s2.LockRun()
	if err != nil {
		t.Fatalf("LockRun while a named lock is held: %v", err)
	}
	run()

	got := make(chan func())
	go func() {
		second, err := s2.LockContext(t.Context(), "base-gates-0123")
		if err != nil {
			t.Error(err)
		}
		got <- second
	}()
	select {
	case <-got:
		t.Fatal("the second LockContext did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	release()
	select {
	case second := <-got:
		second()
	case <-time.After(5 * time.Second):
		t.Fatal("the second LockContext still waits after the release")
	}

	for _, name := range []string{"", "run", "ids", "a/b", "..", "1", "A"} {
		if _, err := s1.LockContext(t.Context(), name); err == nil {
			t.Errorf("LockContext(%q) is allowed", name)
		}
	}
}

// A wait for a lock ends with its context, and the lock can be had once it is
// released.
func TestLockContextEndsWithItsContext(t *testing.T) {
	root := t.TempDir()
	s1, _ := Open(root, "repo")
	s2, _ := Open(root, "repo")
	release, err := s1.LockContext(t.Context(), "owner-repo")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = s2.LockContext(ctx, "owner-repo")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the wait took %v", took)
	}

	ctx, cancel = context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	start = time.Now()
	if _, err = s2.LockContext(ctx, "owner-repo"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the wait took %v", took)
	}

	release()
	again, err := s2.LockContext(t.Context(), "owner-repo")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	again()
}

func TestSaveIsAtomic(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	dir := s.Dir(j.ID)

	// Leftovers of a crashed Save: a partial temp file next to job.json.
	for _, name := range []string{"job.json.tmp", "job.json.tmp-123456"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"ID": 1, "Fea`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Get(j.ID)
	if err != nil || got.ID != j.ID {
		t.Fatalf("Get with leftover temp file: %+v, %v", got, err)
	}
	if jobs, err := s.List(); err != nil || len(jobs) != 1 {
		t.Fatalf("List with leftover temp file: %v, %v", jobs, err)
	}

	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	for i := 0; i < 50; i++ {
		h.Job.Cost = int64(i)
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(j.ID); err != nil || got.Cost != int64(i) {
			t.Fatalf("after Save %d: %+v, %v", i, got, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 { // job.json, job.lock and the two planted leftovers
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("Save left stray files behind: %v", names)
	}
}

func TestSaveRacesWithReaders(t *testing.T) {
	s := newStore(t)
	j := mustAdd(t, s, "a")
	h, err := s.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, err := s.Get(j.ID); err != nil {
				t.Errorf("reader saw a partial job.json: %v", err)
				return
			}
		}
	}()
	h.Job.Notes = []string{strings.Repeat("x", 1<<16)}
	for i := 0; i < 100; i++ {
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()
}

func TestSlugAndTitle(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	hostile := "Add \"x\"; rm -rf /\n\nÜber"
	slug := Slug(hostile)
	if !re.MatchString(slug) {
		t.Errorf("Slug(%q) = %q, want match %s", hostile, slug, re)
	}
	if slug != "add-x-rm-rf-ber" {
		t.Errorf("Slug(%q) = %q, want add-x-rm-rf-ber", hostile, slug)
	}
	title := Title(hostile)
	if title != `Add "x"; rm -rf /` {
		t.Errorf("Title = %q", title)
	}

	long := strings.Repeat("word ", 100)
	if s := Slug(long); !re.MatchString(s) || strings.HasSuffix(s, "-") {
		t.Errorf("Slug(long) = %q", s)
	}
	if n := utf8.RuneCountInString(Title(long)); n > 72 || n == 0 {
		t.Errorf("Title(long) has %d runes", n)
	}

	if got := Slug("日本語"); got != "job" {
		t.Errorf("Slug(日本語) = %q, want job", got)
	}
	if got := Slug(""); got != "job" {
		t.Errorf("Slug(empty) = %q, want job", got)
	}
}

func TestSlugEdges(t *testing.T) {
	cases := map[string]string{
		"  --Hello,   World!!  ": "hello-world",
		"a_b.c/d":                "a-b-c-d",
		"v2 API":                 "v2-api",
		"---":                    "job",
		// Cut at 40 characters must not leave a trailing dash.
		strings.Repeat("a", 39) + " b": strings.Repeat("a", 39),
		strings.Repeat("a", 60):        strings.Repeat("a", 40),
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTitleEdges(t *testing.T) {
	if got := Title("\n \t\n  Hello \t  world \r\nnext"); got != "Hello world" {
		t.Errorf("Title = %q", got)
	}
	if got := Title(" \n\t "); got != "" {
		t.Errorf("Title(blank) = %q, want empty", got)
	}
	jp := strings.Repeat("日", 100)
	got := Title(jp)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 72 {
		t.Errorf("Title(jp) = %d runes, valid=%v; want 72 valid runes", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
	if got := Title(strings.Repeat("a", 71) + " b"); got != strings.Repeat("a", 71) {
		t.Errorf("Title cut at a space = %q", got)
	}
}
