package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

var (
	// ErrBusy means another process holds the job.
	ErrBusy = errors.New("job is in use by another factory process")
	// ErrRunLocked means another process is already running jobs.
	ErrRunLocked = errors.New("another factory run is active")
	// ErrNotFound means the job does not exist.
	ErrNotFound = errors.New("job not found")

	errLocked = errors.New("locked")
)

const (
	jobFile  = "job.json"
	jobLock  = "job.lock"
	idsLock  = "ids.lock"
	runLock  = "run.lock"
	dirPerm  = 0o700
	filePerm = 0o600
)

// Store keeps the jobs of one repo under <stateRoot>/<repoID>.
//
// Lock files are never deleted: removing a flocked file lets a second
// process lock a new file of the same name and break mutual exclusion.
type Store struct {
	dir string
}

// Open creates the repo's state directory if needed.
func Open(stateRoot, repoID string) (*Store, error) {
	if repoID == "" || repoID == "." || repoID == ".." || strings.ContainsRune(repoID, filepath.Separator) {
		return nil, fmt.Errorf("invalid repo id %q", repoID)
	}
	dir := filepath.Join(stateRoot, repoID)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Dir is the job's directory.
func (s *Store) Dir(id int) string { return filepath.Join(s.dir, strconv.Itoa(id)) }

// PassDir is the directory for one pass of the job. The caller creates it.
func (s *Store) PassDir(id, pass int) string {
	return filepath.Join(s.Dir(id), "passes", strconv.Itoa(pass))
}

// Add creates a queued job with the next free ID. IDs are never reused.
func (s *Store) Add(feature string) (Job, error) { return s.AddAfter(feature, 0) }

// AddAfter is Add for a job that waits until job after is merged, if after is
// not 0. It is written with the job.
func (s *Store) AddAfter(feature string, after int) (Job, error) {
	if !utf8.ValidString(feature) {
		return Job{}, errors.New("feature text is not valid UTF-8")
	}
	lock, err := lockFile(filepath.Join(s.dir, idsLock), true)
	if err != nil {
		return Job{}, err
	}
	defer unlock(lock)

	ids, err := s.ids()
	if err != nil {
		return Job{}, err
	}
	id := 1
	if len(ids) > 0 {
		id = ids[len(ids)-1] + 1
	}
	slug := Slug(feature)
	j := Job{
		ID:      id,
		Slug:    slug,
		Feature: feature,
		Stage:   Queued,
		After:   after,
		Branch:  fmt.Sprintf("factory/%d-%s", id, slug),
		Created: time.Now().UTC(),
	}
	if err := os.Mkdir(s.Dir(id), dirPerm); err != nil {
		return Job{}, err
	}
	if err := writeJob(s.Dir(id), j); err != nil {
		return Job{}, err
	}
	return j, nil
}

// ids lists the numbered job directories in ascending order, including
// ones a crash left without a job.json.
func (s *Store) ids() ([]int, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, e := range entries {
		id, err := strconv.Atoi(e.Name())
		if err != nil || id < 1 || strconv.Itoa(id) != e.Name() || !e.IsDir() {
			continue
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids, nil
}

// List returns all jobs by ID. It does not lock: Save renames atomically.
// A directory without job.json is skipped; unreadable JSON is an error.
func (s *Store) List() ([]Job, error) {
	ids, err := s.ids()
	if err != nil {
		return nil, err
	}
	var jobs []Job
	for _, id := range ids {
		j, err := s.Get(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// Get reads a job without locking.
func (s *Store) Get(id int) (Job, error) {
	return readJob(s.Dir(id))
}

// Handle is exclusive access to one job. Change Job, then Save.
type Handle struct {
	Job  Job
	dir  string
	lock *os.File
}

// Acquire takes the job's lock without waiting and returns ErrBusy if
// another process holds it. The job is read after the lock is taken.
func (s *Store) Acquire(id int) (*Handle, error) {
	lock, err := lockFile(filepath.Join(s.Dir(id), jobLock), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if errors.Is(err, errLocked) {
		return nil, ErrBusy
	}
	if err != nil {
		return nil, err
	}
	j, err := readJob(s.Dir(id))
	if err != nil {
		unlock(lock)
		return nil, err
	}
	return &Handle{Job: j, dir: s.Dir(id), lock: lock}, nil
}

// Save writes the job durably and atomically.
func (h *Handle) Save() error {
	if h.lock == nil {
		return errors.New("save on a released job handle")
	}
	return writeJob(h.dir, h.Job)
}

// Release drops the lock. It is safe to call more than once.
func (h *Handle) Release() {
	if h.lock != nil {
		unlock(h.lock)
		h.lock = nil
	}
}

// LockRun takes the lock that lets one process run jobs, or returns ErrRunLocked.
// The returned release func is safe to call more than once.
func (s *Store) LockRun() (release func(), err error) {
	lock, err := lockFile(filepath.Join(s.dir, runLock), false)
	if errors.Is(err, errLocked) {
		return nil, ErrRunLocked
	}
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { unlock(lock) }) }, nil
}

// lockName is the name of a lock that LockContext takes.
var lockName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// lockPoll is how often LockContext tries again for a lock that is held.
const lockPoll = 50 * time.Millisecond

// LockContext takes the lock of the given name, waiting while another holds
// it, until ctx is done: then it returns ctx.Err(). Its file is <name>.lock
// beside the job directories. A name is lower-case letters, digits and dashes,
// and not one of the store's own locks. The returned release func is safe to
// call more than once. The lock is not reentrant, also not in one process.
func (s *Store) LockContext(ctx context.Context, name string) (release func(), err error) {
	if !lockName.MatchString(name) || name+".lock" == idsLock || name+".lock" == runLock {
		return nil, fmt.Errorf("invalid lock name %q", name)
	}
	path := filepath.Join(s.dir, name+".lock")
	for {
		lock, err := lockFile(path, false)
		if err == nil {
			var once sync.Once
			return func() { once.Do(func() { unlock(lock) }) }, nil
		}
		if !errors.Is(err, errLocked) {
			return nil, err
		}
		wait := time.NewTimer(lockPoll)
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil, ctx.Err()
		case <-wait.C:
		}
	}
}

// lockFile opens (creating) the lock file and flocks it exclusively,
// either blocking or failing with errLocked. The lock dies with the process.
// os.OpenFile sets close-on-exec, but a child between fork and exec still holds
// a copy of the descriptor, and flock belongs to the open file description, so
// Close alone may leave the lock held. Release with unlock.
func lockFile(path string, wait bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			break
		}
	}
	if err == syscall.EWOULDBLOCK {
		err = errLocked
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// storedJob is job.json as it is read. Cost and CostBudget come through
// json.Number so that a file the bob-CLI factory wrote, whose costs are
// fractional Bobcoins, still decodes. CostBudget is read only for that: a job
// has no budget now, and the next save drops the field. BuilderCost and
// BuilderTask existed only in that older shape, so their presence marks the
// file as one.
type storedJob struct {
	Job
	Cost              json.Number     `json:"Cost"`
	CostBudget        json.Number     `json:"CostBudget"`
	LegacyBuilderCost json.RawMessage `json:"BuilderCost"`
	LegacyBuilderTask json.RawMessage `json:"BuilderTask"`
}

func readJob(dir string) (Job, error) {
	path := filepath.Join(dir, jobFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j, err := decodeJob(data)
	if err != nil {
		return Job{}, fmt.Errorf("corrupt job file %s: %w", path, err)
	}
	return j, nil
}

// decodeJob reads a job.json of either shape. The bob-CLI factory counted
// Bobcoins, and this harness counts tokens, so an old job's costs cannot be
// carried over: they are zeroed, and the next Save writes the new shape.
func decodeJob(data []byte) (Job, error) {
	var f storedJob
	if err := json.Unmarshal(data, &f); err != nil {
		return Job{}, err
	}
	j := f.Job
	cost, costOK := tokenCount(f.Cost)
	_, budgetOK := tokenCount(f.CostBudget)
	legacy := f.LegacyBuilderCost != nil || f.LegacyBuilderTask != nil
	if legacy || !costOK || !budgetOK {
		j.Cost = 0
	} else {
		j.Cost = cost
	}
	return j, nil
}

// tokenCount reads one stored token figure. An absent figure is zero; a
// fractional or otherwise non-integer one is not a token count at all, which
// is how an old Bobcoin cost shows itself.
func tokenCount(n json.Number) (int64, bool) {
	if n == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(n.String(), 10, 64)
	return v, err == nil
}

// writeJob replaces job.json via temp file, fsync and rename, so readers
// see either the old or the new file, never a partial one.
func writeJob(dir string, j Job) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, jobFile+".tmp-")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Chmod(filePerm); err != nil {
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, jobFile)); err != nil {
		return err
	}
	committed = true
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// unlock releases the flock explicitly, then closes the file. Closing alone
// is not enough: see lockFile.
func unlock(f *os.File) {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}
