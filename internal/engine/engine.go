// Package engine moves jobs from one stage to the next. Ordinary code decides
// what happens; Bob only writes plans, code and reviews.
//
// # What is trusted
//
// Each job has a task repository, which only the program writes. It holds
// the task branch: the work of the job so far. Workers never work in it. Each
// gets a clone of its own, made with git clone --shared from the task
// repository, and controls all of that clone. Nothing in there may ever lead
// to a pass without proof: not its configuration, hooks, attributes, index,
// object store or refs, and not files that are ignored, untracked or in an
// embedded repository. So the program takes only commits from a worker's
// clone, which the task repository fetches and merges. It merges the base
// branch, and what others pushed to the job's branch at origin, looks for
// protected paths and runs the gates in a repository of its own, the job's
// verify directory, made afresh each time. The task branch then moves on to
// that merge, which the task repository fetches from there before anything
// has run in it. What is published is the commit that passed there. The
// reviewers read a fresh checkout of it, with nothing that the gates have
// left. The manager and the planner only read the task repository.
//
// Nor may anything in a worker's clone make the program change files
// elsewhere. Once it has made the clone, its own git writes nothing in it, and
// runs no command that the worker has configured there. The git commands that
// use the clone's repository tell where a branch is and send it, which only
// reads. Uncommitted work is found with the task repository, by looking at the
// clone's files. A clone shares the task repository's objects, so the task
// repository is never removed or made again while the job has clones.
//
// Out of scope is an agent that writes outside its clone, since the owner
// chose to run it without isolation, and so is committed code or a gate
// that reads or writes a path outside its checkout. That is in the diff, which
// the reviewers and the owner read. Committed symbolic links are not a way
// out of the checkout: one that the job adds or changes may not be absolute or
// have a .. in its target, and no link may lead outside on the file system,
// unless it is one of the base branch that did so before by what the commit
// says.
package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/memory"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/review"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// Runner runs one agent step against the gateway.
type Runner interface {
	Run(context.Context, runtime.Request) (runtime.Result, error)
}

// Forge is where pull requests are.
type Forge interface {
	Upsert(ctx context.Context, p forge.PR) (string, error)
	State(ctx context.Context, dir, prURL string) (string, error)
	Comment(ctx context.Context, dir, prURL, text string) error
	Feedback(ctx context.Context, dir, prURL string) (string, error)
	Available(ctx context.Context, host string) error
}

// Engine works on the jobs of one repo.
type Engine struct {
	Store  *job.Store
	Owner  gitx.Owner
	Runner Runner
	Forge  Forge
	// LocalConfig is the owner's directory of config for the repo, or "".
	// Its factory.yml, if there is one, is the config instead of the repo's.
	LocalConfig string
	// Out gets a line for each thing that happens to a job, one whole line at
	// a time.
	Out io.Writer

	// outMu guards the writes to Out, usedLocal and toldLocal: a run works on
	// several jobs at once.
	outMu sync.Mutex
	// usedLocal means that a local config was read, and toldLocal that Out
	// has been told so.
	usedLocal, toldLocal bool

	// steerMu guards stepping, steered and running.
	steerMu sync.Mutex
	// running means that a run of this engine is going, so a decision would
	// read a note that Steer takes.
	running bool
	// stepping counts the steps that are running for each job, so that the
	// viewer knows a job is busy.
	stepping map[int]int
	// steered holds the owner's notes for each job's next decision.
	steered map[int]*steerNotes

	// removeClone removes a worker's clone whose piece is final, or is nil
	// for gitx.RemoveTree. A test sets it to look at the clone first.
	removeClone func(dir string) error

	// busMu guards bus, which reviewers call at once: a step's events reach
	// the viewer from the step's own goroutine, and a reviewer group has
	// several.
	busMu sync.Mutex
	// bus is the sink SetBus set, or nil when no one is watching. It is told
	// every event of every step as it happens; the events are still written to
	// the step's transcript either way.
	bus func(StepEvent)
}

// StepEvent is one thing that happened in a running step, and where: the job
// it belongs to and the agent that did it. The engine gives its sink every
// event as the runtime emits it, in order within a step.
type StepEvent struct {
	Job   int
	Agent runtime.Agent
	Event runtime.Event
}

// SetBus sets the sink of the events of every step the engine runs. Wiring it
// is observation only: the runtime still writes each event to the step's
// transcript. The sink is called from the step's own goroutine, so it should
// not block. A nil sink discards the events. SetBus is safe to call from any
// goroutine, and so must the sink be: the reviewers of a pass call it at
// once.
func (e *Engine) SetBus(sink func(StepEvent)) {
	e.busMu.Lock()
	e.bus = sink
	e.busMu.Unlock()
}

// stepBus is the runtime bus of one step of job id, or nil when no sink is
// set. Every call site gets it from the engine, so none needs to know about
// the viewer.
func (e *Engine) stepBus(id int, agent runtime.Agent) runtime.Bus {
	e.busMu.Lock()
	defer e.busMu.Unlock()
	if e.bus == nil {
		return nil
	}
	return &fanout{engine: e, id: id, agent: agent}
}

// fanout is one step's runtime.Bus: it adds the job and agent to each event
// and gives it to the engine's sink.
type fanout struct {
	engine *Engine
	id     int
	agent  runtime.Agent
}

func (f *fanout) Event(ev runtime.Event) {
	// The sink is read under the lock, but called outside it: a sink that
	// called SetBus, or one that is slow, must not hold up the engine.
	f.engine.busMu.Lock()
	sink := f.engine.bus
	f.engine.busMu.Unlock()
	if sink != nil {
		sink(StepEvent{Job: f.id, Agent: f.agent, Event: ev})
	}
}

// The files and directories of a job, in its directory.
const (
	planFile  = "plan.md"
	stuckFile = "stuck.md"
	// planNextFile is a plan that is about to replace plan.md: see
	// saveWithPlan. previousPlanFile is the plan that the manager's change,
	// which needs the owner, replaced.
	planNextFile     = "plan.md.next"
	previousPlanFile = "plan.previous.md"
	// taskDir is the task repository, and workersDir holds the clone of each
	// worker, by the number of its piece.
	taskDir    = "task"
	workersDir = "workers"
	// decisionsFile is the log of the manager's decisions.
	decisionsFile = "decisions.jsonl"
	// verifyDir is the program's own repository, to verify the job in.
	verifyDir = "verify"
	// pidSuffix is how the PID file of every step ends. Each lies directly in
	// the job's directory, never in a directory below it: see killLeftovers.
	pidSuffix = ".pid"
	// agentNotesFile is an agent's memory, in its memory directory.
	agentNotesFile = "memory.md"
)

// How much of an agent's step log primes it, and how much its log keeps.
const (
	primeLogLines = 50
	keepLogLines  = 200
)

// defaultBase is the base branch of a working copy whose .factory.yml names
// none, as in package config. Without the file, it is origin's default branch.
const defaultBase = "main"

var (
	// errNoPlan means the reply is not a plan.
	errNoPlan = errors.New("the reply is not a valid plan")
	// errBobTimeout means that a step ran longer than it may. A timeout of
	// anything else is not the job's fault, or says itself that it is.
	errBobTimeout = errors.New("the step was stopped")
)

func (e *Engine) path(id int, name string) string {
	return filepath.Join(e.Store.Dir(id), name)
}

// say tells Out. The first time after a local config was read, it tells
// which config that is first. It is safe to call from any goroutine.
func (e *Engine) say(format string, args ...any) {
	e.outMu.Lock()
	defer e.outMu.Unlock()
	if e.usedLocal && !e.toldLocal {
		e.toldLocal = true
		fmt.Fprintf(e.Out, "using config %s\n", e.localPath())
	}
	fmt.Fprintf(e.Out, format+"\n", args...)
}

// acquire takes the job. The caller defers its Release, which also keeps the
// handle, and with it the lock, from being garbage collected.
func (e *Engine) acquire(id int) (*job.Handle, error) {
	h, err := e.Store.Acquire(id)
	if err != nil {
		return nil, fmt.Errorf("job %d: %w", id, err)
	}
	return h, nil
}

// Config is the config that the jobs use now, read as a step reads it.
func (e *Engine) Config(ctx context.Context) (config.Config, error) {
	return e.loadConfig(ctx)
}

// loadConfig fetches the base branch and reads the config on it. The owner's
// working copy only says which branch that is. A local config is read instead,
// and names the branch itself.
func (e *Engine) loadConfig(ctx context.Context) (config.Config, error) {
	cfg, found, err := e.localConfig()
	if err != nil {
		return config.Config{}, err
	}
	if found {
		e.outMu.Lock()
		e.usedLocal = true
		e.outMu.Unlock()
		if err := e.Owner.Fetch(ctx, cfg.Base); err != nil {
			return config.Config{}, fmt.Errorf("the base branch %s, which %s names: %w", cfg.Base, e.localPath(), err)
		}
		return cfg, nil
	}

	base, err := e.repoBase(ctx)
	if err != nil {
		return config.Config{}, err
	}
	if err := e.Owner.Fetch(ctx, base); err != nil {
		return config.Config{}, err
	}
	return e.fetchedConfig(ctx, base)
}

// repoBase is the base branch that the owner's working copy names, without a
// local config.
func (e *Engine) repoBase(ctx context.Context) (string, error) {
	local := filepath.Join(e.Owner.Dir, config.Filename)
	data, err := os.ReadFile(local)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return "", err
	}
	var named struct{ Base string }
	if err := yaml.Unmarshal(data, &named); err != nil {
		return "", fmt.Errorf("%s: %w", local, err)
	}
	if !missing {
		return cmp.Or(named.Base, defaultBase), nil
	}
	// As on a branch from before the file.
	base, err := e.Owner.LikelyBase(ctx)
	if err != nil {
		return "", fmt.Errorf("there is no %s to name the base branch, and: %w", local, err)
	}
	return base, nil
}

// ConfigName names the config that the jobs use now: the local config file,
// or the repo's on its base branch. Nothing is fetched or parsed.
func (e *Engine) ConfigName(ctx context.Context) (string, error) {
	if _, found, err := e.readLocal(); found || err != nil {
		return e.localPath(), err
	}
	base, err := e.repoBase(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s on origin/%s", config.Filename, base), nil
}

// fetchedConfig is the config on the base branch as it was last fetched, or
// the local config.
func (e *Engine) fetchedConfig(ctx context.Context, base string) (config.Config, error) {
	if cfg, found, err := e.localConfig(); found || err != nil {
		return e.localBase(cfg, base, err)
	}
	data, err := e.Owner.Show(ctx, base, config.Filename)
	return e.baseConfig(base, data, err)
}

// repoConfigAt is the config on a commit of the base branch.
func (e *Engine) repoConfigAt(ctx context.Context, commit, base string) (config.Config, error) {
	data, err := e.Owner.ShowAt(ctx, commit, config.Filename)
	return e.baseConfig(base, data, err)
}

// baseConfig is the config that was read from the base branch with err.
func (e *Engine) baseConfig(base string, data []byte, err error) (config.Config, error) {
	if errors.Is(err, gitx.ErrNoFile) {
		return config.Config{}, fmt.Errorf("origin/%s has no %s: commit and push it to the base branch %s", base, config.Filename, base)
	}
	if err != nil {
		return config.Config{}, err
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return config.Config{}, fmt.Errorf("%s on origin/%s: %w", config.Filename, base, badConfig{err})
	}
	if cfg.Base != base {
		return config.Config{}, fmt.Errorf("the base branch is %s according to %s, but %s according to %s on origin/%s: make them agree",
			base, filepath.Join(e.Owner.Dir, config.Filename), cfg.Base, config.Filename, base)
	}
	return cfg, nil
}

// badConfig is a config of the repo that does not parse or is not valid in
// it, as one in an older format.
type badConfig struct{ err error }

func (b badConfig) Error() string { return b.err.Error() }
func (b badConfig) Unwrap() error { return b.err }

// localBase is the local config that was read with err, if it is for base.
func (e *Engine) localBase(cfg config.Config, base string, err error) (config.Config, error) {
	if err != nil {
		return config.Config{}, err
	}
	if cfg.Base != base {
		return config.Config{}, fmt.Errorf("the base branch is %s, but %s names %s now", base, e.localPath(), cfg.Base)
	}
	return cfg, nil
}

// localPath is the local config file.
func (e *Engine) localPath() string {
	return filepath.Join(e.LocalConfig, config.LocalFile)
}

// readLocal reads the local config file. found is false if there is none.
func (e *Engine) readLocal() (data []byte, found bool, err error) {
	if e.LocalConfig == "" {
		return nil, false, nil
	}
	return config.ReadFile(e.localPath())
}

// localConfig is the local config, if there is one.
func (e *Engine) localConfig() (cfg config.Config, found bool, err error) {
	data, found, err := e.readLocal()
	if err != nil || !found {
		return config.Config{}, found, err
	}
	cfg, err = config.ParseFile(e.localPath(), data)
	return cfg, true, err
}

// pin is the config that a job is checked, reviewed and published with, as
// it was read at once.
type pin struct {
	cfg config.Config
	// hash is what the job's ConfigHash has to be for it.
	hash string
	// reviewers has the instructions of the reviewers.
	reviewers review.Files
}

// pinned is the config on a commit of the base branch, or the local config.
// The local config file and the reviewer files that it names are read once,
// and what pin hashes is what it has.
func (e *Engine) pinned(ctx context.Context, commit, base string) (pin, error) {
	data, found, err := e.readLocal()
	if err != nil {
		return pin{}, err
	}
	if !found {
		cfg, err := e.repoConfigAt(ctx, commit, base)
		return pin{cfg: cfg, reviewers: review.AtCommit(e.Owner, commit)}, err
	}
	p, err := e.localPin(ctx, data)
	if err == nil {
		p.cfg, err = e.localBase(p.cfg, base, nil)
	}
	return p, err
}

// localPin is pinned for the content of the local config file, whatever its
// base branch.
func (e *Engine) localPin(ctx context.Context, data []byte) (pin, error) {
	cfg, err := config.ParseFile(e.localPath(), data)
	if err != nil {
		return pin{}, err
	}
	dir := filepath.Join(e.LocalConfig, config.LocalReviewers)
	files, read := review.InDir(dir), map[string][]byte{}
	h := sha256.New()
	// Each part with its length, so that no two configs give the same.
	part := func(b []byte) { fmt.Fprintf(h, "%d\n%s", len(b), b) }
	part(data)
	for _, name := range cfg.Reviewers {
		part([]byte(name))
		content, _, err := files(ctx, name)
		switch {
		case errors.Is(err, gitx.ErrNoFile):
			fmt.Fprint(h, "none\n")
		case err != nil:
			return pin{}, err
		default:
			fmt.Fprint(h, "file\n")
			part(content)
			read[name] = content
		}
	}
	return pin{
		cfg:  cfg,
		hash: "local:" + hex.EncodeToString(h.Sum(nil)),
		reviewers: func(_ context.Context, name string) ([]byte, string, error) {
			where := filepath.Join(dir, name+".md")
			if content, ok := read[name]; ok {
				return content, where, nil
			}
			return nil, where, fmt.Errorf("%s: %w", where, gitx.ErrNoFile)
		},
	}, nil
}

// configHash is what the job's ConfigHash has to be with the config as it is
// now: "" if there is no local config.
func (e *Engine) configHash(ctx context.Context) (string, error) {
	data, found, err := e.readLocal()
	if err != nil || !found {
		return "", err
	}
	p, err := e.localPin(ctx, data)
	return p.hash, err
}

// configChanged tells whether the config is not the one that the job was
// checked with. Switching between the local and the repo's is a change.
func (e *Engine) configChanged(ctx context.Context, j job.Job) (bool, error) {
	hash, err := e.configHash(ctx)
	return hash != j.ConfigHash, err
}

// errConfigChanged is why a job whose config has changed goes back to its gates.
var errConfigChanged = errors.New("the config has changed since the gates")

// workerMemory is the memory that every worker of a job shares.
const workerMemory = "worker"

// memoryDir is the directory of one agent's memory in a job. The workers of
// a job share one: a worker's number only says which piece it has.
func (e *Engine) memoryDir(id int, agent runtime.Agent) string {
	name := string(agent)
	if strings.HasPrefix(name, workerMemory+"-") {
		name = workerMemory
	}
	return memory.AgentDir(e.Store.Dir(id), name)
}

// factoryRoot is the store's root, beside the job directories, where the
// repository memory lives.
func (e *Engine) factoryRoot(id int) string {
	return filepath.Dir(e.Store.Dir(id))
}

// FactoryRoot is the store's root, beside the job directories, where the
// repository memory lives. It is one root for every job, so the owner can
// reach the memory files without naming a job.
func (e *Engine) FactoryRoot() string {
	return e.factoryRoot(0)
}

// primed gives a request the agent's memory: the repository memory, its own
// memory.md and the tail of its log.md are the priming, and the notes tool
// appends to memory.md. Memory files live outside the step's directory, so
// the protected paths of the job are unchanged.
func (e *Engine) primed(j job.Job, r runtime.Request) runtime.Request {
	dir := e.memoryDir(j.ID, r.Agent)
	notes, _ := os.ReadFile(filepath.Join(dir, agentNotesFile))
	repo, _ := os.ReadFile(memory.RepoPath(e.factoryRoot(j.ID)))
	r.Prime = memory.Prime(string(repo), string(notes), memory.ReadLog(dir, primeLogLines))
	r.Notes = func(note string) error { return memory.AppendNote(dir, note) }
	return r
}

// logStep appends what one step did to its agent's log, and keeps that log
// short. The line is the harness's own deterministic record of the step.
func (e *Engine) logStep(j job.Job, agent runtime.Agent, res runtime.Result, runErr error) error {
	if agent == "" {
		return nil // not a step of an agent
	}
	where := string(j.Stage)
	if j.Stage == job.Working {
		where = fmt.Sprintf("pass %d, %s", j.Pass, j.Phase)
	}
	outcome := "finished"
	if runErr != nil {
		first, _, _ := strings.Cut(runErr.Error(), "\n")
		outcome = "failed: " + first
	}
	dir := e.memoryDir(j.ID, agent)
	line := fmt.Sprintf("%s: %s %s (%d tokens)", where, agent, outcome, res.Usage.Total())
	if err := memory.AppendLog(dir, line); err != nil {
		return err
	}
	return memory.Compact(dir, keepLogLines)
}

// learn files a suggestion in the repository's learned memory. The harness is
// its only writer; agents never reach that file.
func (e *Engine) learn(id int, source, text string) error {
	return memory.Learn(memory.LearnedPath(e.factoryRoot(id)), source, text)
}

// steerNotes are the owner's notes for a job's next decision. They wait in
// pending; takeSteer moves them into the job, and dropSteer removes them once
// the decision is saved.
type steerNotes struct {
	pending, taken []string
}

// ErrNoRun means that no run of this engine is going, so no decision of it
// would read a note.
var ErrNoRun = errors.New("no run of this process is going, so no decision would read the note")

// Steer queues the owner's note for the manager's next decision of job id.
// It takes the note only while a run of this engine is going and the job is
// working: that run is the only one there can be, and it works on every
// working job until the job leaves working or the run ends. Otherwise, or if
// the note is empty, it returns why not, and ErrNoRun if no run is going.
// Running steps are not steered: not the workers, and not a decision that is
// being made. The note goes to the decision after it. A note that no decision
// takes is kept in the job's notes when the job leaves working or the run
// ends. Steer is safe to call from any goroutine.
func (e *Engine) Steer(id int, note string) error {
	if strings.TrimSpace(note) == "" {
		return errors.New("the note is empty")
	}
	// The stage is read under the lock, so that a job that leaves working
	// either is seen to by this call, or has the note taken by keepSteer,
	// which waits for the lock. So does the end of the run: see closeSteer.
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	if !e.running {
		return ErrNoRun
	}
	j, err := e.Store.Get(id)
	if err != nil {
		return err
	}
	if j.Stage != job.Working {
		return fmt.Errorf("job %d is in stage %s, so no decision is coming for it", id, j.Stage)
	}
	if e.steered == nil {
		e.steered = map[int]*steerNotes{}
	}
	n := e.steered[id]
	if n == nil {
		n = &steerNotes{}
		e.steered[id] = n
	}
	n.pending = append(n.pending, note)
	return nil
}

// openSteer is for the start of a run: Steer takes notes from now on.
func (e *Engine) openSteer() {
	e.steerMu.Lock()
	e.running = true
	e.steerMu.Unlock()
}

// closeSteer is for the end of a run, however it ends: Steer takes no more
// notes, and those that no decision took are kept in their jobs' notes, so
// that the next run reads them. A job that cannot be had now keeps its notes
// in memory, for the next run of this engine, and the error says so.
func (e *Engine) closeSteer() error {
	e.steerMu.Lock()
	e.running = false
	ids := slices.Sorted(maps.Keys(e.steered))
	e.steerMu.Unlock()
	var failed []error
	for _, id := range ids {
		h, err := e.acquire(id)
		if err != nil {
			failed = append(failed, fmt.Errorf("job %d: the owner's notes are not kept in the job: %w", id, err))
			continue
		}
		failed = append(failed, e.keepSteer(h))
		h.Release()
	}
	return errors.Join(failed...)
}

// keepSteer is for a job that is no longer working, is about to be reworked,
// or whose run has ended: it keeps the notes that Steer queued and no
// decision took, in the job's notes, so that the manager of the job's next
// pass, or the workers it goes on with, read them. Each is said on Out, so
// that none is lost in silence. The caller has saved the job's stage, and
// holds its handle. If the job cannot be saved, the notes stay queued.
func (e *Engine) keepSteer(h *job.Handle) error {
	e.steerMu.Lock()
	n := e.steered[h.Job.ID]
	delete(e.steered, h.Job.ID)
	e.steerMu.Unlock()
	if n == nil || len(n.pending) == 0 {
		return nil
	}
	notes := h.Job.Notes
	h.Job.Notes = append(slices.Clone(notes), n.pending...)
	if err := h.Save(); err != nil {
		h.Job.Notes = notes
		e.steerMu.Lock()
		if e.steered == nil {
			e.steered = map[int]*steerNotes{}
		}
		if again := e.steered[h.Job.ID]; again != nil {
			again.pending = append(n.pending, again.pending...)
		} else {
			e.steered[h.Job.ID] = &steerNotes{pending: n.pending}
		}
		e.steerMu.Unlock()
		return err
	}
	for _, note := range n.pending {
		e.say("job %d: no decision came for the note %q, so it is kept in the job's notes", h.Job.ID, note)
	}
	return nil
}

// takeSteer saves the notes that Steer queued into the job's notes, for the
// decision that is about to be asked.
func (e *Engine) takeSteer(h *job.Handle) error {
	e.steerMu.Lock()
	n := e.steered[h.Job.ID]
	if n == nil || len(n.pending) == 0 {
		e.steerMu.Unlock()
		return nil
	}
	notes := n.pending
	n.taken, n.pending = append(n.taken, notes...), nil
	e.steerMu.Unlock()
	h.Job.Notes = append(h.Job.Notes, notes...)
	return h.Save()
}

// dropSteer removes the notes that takeSteer took from the job's notes, now
// that the decision they were for is saved. Notes of the job's own, such as a
// rework's, stay for the workers.
func (e *Engine) dropSteer(h *job.Handle) error {
	e.steerMu.Lock()
	var taken []string
	if n := e.steered[h.Job.ID]; n != nil {
		taken, n.taken = n.taken, nil
	}
	e.steerMu.Unlock()
	if len(taken) == 0 {
		return nil
	}
	for _, note := range taken {
		if i := slices.Index(h.Job.Notes, note); i >= 0 {
			h.Job.Notes = slices.Delete(h.Job.Notes, i, i+1)
		}
	}
	return h.Save()
}

// Stepping reports whether a step of job id is running: the planner, the
// manager, the workers of a pass or a reviewer. The viewer reads transcripts
// of finished steps only, so this tells it which pass is live. It is safe to call from any goroutine.
func (e *Engine) Stepping(id int) bool {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	return e.stepping[id] > 0
}

// inStep records that a step of job id is running, and returns the function
// that records its end. Steps of one job may run at once.
func (e *Engine) inStep(id int) (done func()) {
	e.steerMu.Lock()
	if e.stepping == nil {
		e.stepping = map[int]int{}
	}
	e.stepping[id]++
	e.steerMu.Unlock()
	return func() {
		e.steerMu.Lock()
		e.stepping[id]--
		if e.stepping[id] == 0 {
			delete(e.stepping, id)
		}
		e.steerMu.Unlock()
	}
}

// runStep runs one agent step within the limits and adds what it used to the
// job, also when it failed.
//
// It changes the job, so it is not for concurrent use on one handle. To run n
// steps at once, run them concurrently with callStep, and call addCost from
// the one goroutine that owns the handle as the results arrive.
func (e *Engine) runStep(ctx context.Context, h *job.Handle, r runtime.Request, cfg config.Config) (runtime.Result, error) {
	r = withinLimits(r, cfg.Limits)
	done := e.inStep(h.Job.ID)
	r.Bus = e.stepBus(h.Job.ID, r.Agent)
	res, err := e.callStep(ctx, r)
	done()
	saveErr := errors.Join(addCost(h, res.Usage.Total()), e.logStep(h.Job, r.Agent, res, err))
	return res, withSaveError(err, saveErr)
}

// callStep runs one step, and makes it plain in the error if it took too
// long.
func (e *Engine) callStep(ctx context.Context, r runtime.Request) (runtime.Result, error) {
	res, err := e.Runner.Run(ctx, r)
	if ctx.Err() == nil && errors.Is(err, proc.ErrTimeout) {
		err = fmt.Errorf("%w: %w", errBobTimeout, err)
	}
	return res, err
}

// withinLimits returns r with the limits of one step.
func withinLimits(r runtime.Request, limits config.Limits) runtime.Request {
	r.Timeout = limits.StepTimeout
	r.MaxTurns = limits.StepTurns
	return r
}

// addCost records what one step used.
func addCost(h *job.Handle, used int64) error {
	h.Job.Cost += used
	return h.Save()
}

// isOwnFault tells whether a step failed for a reason that is the job's own:
// Bob's, or what is in a clone of the job. Anything else, such as a missing key or a full disk, would hit
// other jobs too. The caller checks for cancellation first, and does not join
// the error of one attempt with that of another: one own fault among them
// would hide the rest.
func isOwnFault(err error) bool {
	if errors.Is(err, runtime.ErrUnavailable) {
		return false
	}
	for _, own := range []error{runtime.ErrTurnLimit, runtime.ErrFailed, errBobTimeout, errNoPlan, errBadVerdict, errNoDecision, gitx.ErrClone} {
		if errors.Is(err, own) {
			return true
		}
	}
	return false
}

// stick makes the job stuck: it tells the owner why and what to do about it
// in stuck.md, then saves the stage. next is where rework continues.
func (e *Engine) stick(h *job.Handle, reason string, next job.Stage) error {
	return e.stickFor(h, reason, "", next, false)
}

// stickWith is stick with more for the owner to read in stuck.md, detail,
// than the reason has.
func (e *Engine) stickWith(h *job.Handle, reason, detail string, next job.Stage) error {
	return e.stickFor(h, reason, detail, next, false)
}

// stickFor is stickWith for a job that, if bobFailed, is stuck because Bob
// failed.
func (e *Engine) stickFor(h *job.Handle, reason, detail string, next job.Stage, bobFailed bool) error {
	text := e.stuckText(h.Job, reason, next)
	if detail != "" {
		text += "\n## More\n\n" + strings.TrimSpace(detail) + "\n"
	}
	if err := writeAtomic(e.path(h.Job.ID, stuckFile), text); err != nil {
		return err
	}
	h.Job.Stage, h.Job.Next, h.Job.StuckReason, h.Job.BobFailed = job.Stuck, next, reason, bobFailed
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.learn(h.Job.ID, "stuck", strings.TrimSpace(reason)); err != nil {
		return fmt.Errorf("job %d is stuck, but: %w", h.Job.ID, err)
	}
	first, _, _ := strings.Cut(reason, "\n")
	e.say("job %d: stuck: %s", h.Job.ID, first)
	return nil
}

// bobFailed tells whether a step failed only because the agent did, which may
// have nothing to do with the job. If it worked in between, that is not so.
func bobFailed(err error) bool {
	for _, worked := range []error{runtime.ErrTurnLimit, errBobTimeout, errBadVerdict} {
		if errors.Is(err, worked) {
			return false
		}
	}
	return errors.Is(err, runtime.ErrFailed)
}

func (e *Engine) stuckText(j job.Job, reason string, next job.Stage) string {
	// What continues the job once it has been reworked or approved.
	proceed := "factory run"
	if next == job.Queued {
		proceed = "factory plan"
	}
	var b strings.Builder
	stage := string(j.Stage)
	if j.Stage == job.Working {
		stage = fmt.Sprintf("%s, pass %d, %s", j.Stage, j.Pass, j.Phase)
	}
	fmt.Fprintf(&b, "# Job %d is stuck: %s\n\nStage: %s\n\n## Why\n\n%s\n\n", j.ID, job.Title(j.Feature), stage, strings.TrimSpace(reason))
	fmt.Fprintf(&b, "## What you can do\n\n")
	fmt.Fprintf(&b, "- See the job's files, which are in %s: `factory show %d`\n", e.Store.Dir(j.ID), j.ID)
	fmt.Fprintf(&b, "- Try again from %s: `factory rework %d`, then `%s`\n", where(next), j.ID, proceed)
	note := fmt.Sprintf("`factory rework %d \"<note>\"`, then `%s`", j.ID, proceed)
	switch next {
	case at(job.PhaseNext):
		fmt.Fprintf(&b, "- Try again and tell the manager what to do: %s. The manager reads the note when it decides the pass\n", note)
	case at(job.PhaseWork):
		fmt.Fprintf(&b, "- Try again and tell the workers what to do: %s. The workers read the note, as the job goes on with their pieces\n", note)
	case job.Queued:
		fmt.Fprintf(&b, "- Try again and say what the plan is to be like: %s\n", note)
	default:
		fmt.Fprintf(&b, "- Tell the manager what to do: %s. The manager reads notes when it decides a pass, so with one the job starts a new pass\n", note)
	}
	if j.PlanHash != "" {
		fmt.Fprintf(&b, "- Change the plan: edit %s, then `factory approve %d`, then `factory run`\n", e.path(j.ID, planFile), j.ID)
	}
	fmt.Fprintf(&b, "- Give up on the job: `factory drop %d`\n", j.ID)
	return b.String()
}

// where names where a job goes on: a stage, or a phase of the working stage.
func where(next job.Stage) string {
	if _, ok := phaseOf(next); ok {
		return "phase " + string(next)
	}
	return "stage " + string(next)
}

// removeStuckFile removes stuck.md. The caller has saved a stage that is not
// stuck, so that a stuck job always has the file.
func (e *Engine) removeStuckFile(id int) error {
	return removeFile(e.path(id, stuckFile))
}

// planCurrent tells whether plan.md is the plan that was approved. If not,
// the caller moves the job back to plan-ready.
func (e *Engine) planCurrent(ctx context.Context, h *job.Handle) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return e.planApproved(h.Job)
}

// planApproved is planCurrent for a job as it was read, also one in use.
func (e *Engine) planApproved(j job.Job) (bool, error) {
	data, err := os.ReadFile(e.path(j.ID, planFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := plan.Parse(string(data)); err != nil {
		return false, nil
	}
	return plan.Hash(data) == j.PlanHash, nil
}

// taskPath is the job's task repository. It is an error if that is not a
// place in the job's directory, since it gets removed.
func (e *Engine) taskPath(id int) (string, error) {
	path := e.path(id, taskDir)
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(e.Store.Dir(id))
	if err != nil {
		return "", err
	}
	if real != filepath.Join(dir, taskDir) {
		return "", fmt.Errorf("%s is a link to %s; remove the link", path, real)
	}
	return path, nil
}

// killLeftovers ends what a killed factory left running for the job. It looks
// for PID files directly in the job's directory, so that is where every step
// keeps its own, each worker's too. Below it, in a clone, such a file could be
// anyone's.
func (e *Engine) killLeftovers(id int) error {
	entries, err := os.ReadDir(e.Store.Dir(id))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), pidSuffix) {
			continue
		}
		if err := proc.KillStale(e.path(id, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// writeAtomic replaces a file of a job, readable by the owner only. The
// rename becomes durable with the job's next Save, which syncs the directory.
func writeAtomic(path, content string) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
